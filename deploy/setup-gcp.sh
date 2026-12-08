#!/usr/bin/env bash
# Configuración única de GCP para desplegar este servicio desde GitHub Actions sin claves
# (Workload Identity Federation). Idempotente: se puede volver a ejecutar.
#
#   ./deploy/setup-gcp.sh <PROJECT_ID> [servicio] [repo]
#
# Varios servicios pueden compartir el mismo proyecto: el pool de WIF, el deployer y el
# Artifact Registry son comunes; cada servicio tiene su propia cuenta de runtime sin roles.
set -euo pipefail

PROJECT_ID=${1:?uso: setup-gcp.sh <PROJECT_ID> [servicio] [repo]}
SERVICE=${2:-strangler-proxy}
REPO=${3:-$SERVICE}
OWNER=${GITHUB_OWNER:-facundogirardi}
REGION=${REGION:-us-central1}   # región de nivel 1: aplica la capa gratuita de Cloud Run
AR_REPO=apps
POOL=github
PROVIDER=github
DEPLOYER=github-deployer
RUNTIME="${SERVICE:0:26}-run"
HERE=$(cd "$(dirname "$0")" && pwd)
POLICY="$HERE/cleanup-policy.json"
command -v cygpath >/dev/null && POLICY=$(cygpath -w "$POLICY")  # Git Bash en Windows

gcloud config set project "$PROJECT_ID" >/dev/null
NUMBER=$(gcloud projects describe "$PROJECT_ID" --format='value(projectNumber)')

echo "==> Habilitando APIs"
gcloud services enable run.googleapis.com artifactregistry.googleapis.com \
  iam.googleapis.com iamcredentials.googleapis.com sts.googleapis.com

echo "==> Artifact Registry ($AR_REPO) con limpieza de imágenes viejas"
gcloud artifacts repositories describe "$AR_REPO" --location "$REGION" >/dev/null 2>&1 ||
  gcloud artifacts repositories create "$AR_REPO" --repository-format docker --location "$REGION" \
    --description "Imagenes de las apps del portfolio"
gcloud artifacts repositories set-cleanup-policies "$AR_REPO" --location "$REGION" \
  --policy "$POLICY" --no-dry-run >/dev/null

echo "==> Cuentas de servicio"
for sa in "$DEPLOYER" "$RUNTIME"; do
  gcloud iam service-accounts describe "$sa@$PROJECT_ID.iam.gserviceaccount.com" >/dev/null 2>&1 ||
    gcloud iam service-accounts create "$sa" --display-name "$sa"
done
DEPLOYER_SA="$DEPLOYER@$PROJECT_ID.iam.gserviceaccount.com"
RUNTIME_SA="$RUNTIME@$PROJECT_ID.iam.gserviceaccount.com"

# El deployer solo puede desplegar en Cloud Run, subir imágenes y usar las SA de runtime.
# Las SA de runtime no tienen ningún rol: los servicios no acceden a otros recursos de GCP.
gcloud projects add-iam-policy-binding "$PROJECT_ID" --member "serviceAccount:$DEPLOYER_SA" \
  --role roles/run.admin --condition None >/dev/null
gcloud artifacts repositories add-iam-policy-binding "$AR_REPO" --location "$REGION" \
  --member "serviceAccount:$DEPLOYER_SA" --role roles/artifactregistry.writer >/dev/null
gcloud iam service-accounts add-iam-policy-binding "$RUNTIME_SA" \
  --member "serviceAccount:$DEPLOYER_SA" --role roles/iam.serviceAccountUser >/dev/null

echo "==> Workload Identity Federation (solo repos de $OWNER)"
gcloud iam workload-identity-pools describe "$POOL" --location global >/dev/null 2>&1 ||
  gcloud iam workload-identity-pools create "$POOL" --location global --display-name "GitHub Actions"
gcloud iam workload-identity-pools providers describe "$PROVIDER" --location global \
  --workload-identity-pool "$POOL" >/dev/null 2>&1 ||
  gcloud iam workload-identity-pools providers create-oidc "$PROVIDER" --location global \
    --workload-identity-pool "$POOL" --display-name "GitHub" \
    --issuer-uri "https://token.actions.githubusercontent.com" \
    --attribute-mapping "google.subject=assertion.sub,attribute.repository=assertion.repository,attribute.repository_owner=assertion.repository_owner" \
    --attribute-condition "assertion.repository_owner == '$OWNER'"

gcloud iam service-accounts add-iam-policy-binding "$DEPLOYER_SA" \
  --role roles/iam.workloadIdentityUser \
  --member "principalSet://iam.googleapis.com/projects/$NUMBER/locations/global/workloadIdentityPools/$POOL/attribute.repository/$OWNER/$REPO" >/dev/null
echo "    $OWNER/$REPO puede desplegar"

WIF="projects/$NUMBER/locations/global/workloadIdentityPools/$POOL/providers/$PROVIDER"

echo "==> Variables de GitHub Actions"
set_var() { gh variable set "$1" -R "$OWNER/$REPO" -b "$2"; }
if gh auth status >/dev/null 2>&1; then
  set_var GCP_PROJECT_ID "$PROJECT_ID"
  set_var GCP_REGION "$REGION"
  set_var GCP_WIF_PROVIDER "$WIF"
  set_var GCP_DEPLOYER_SA "$DEPLOYER_SA"
  set_var GCP_RUNTIME_SA "$RUNTIME_SA"
  set_var GCP_AR_REPO "$AR_REPO"
  echo "Listo. Para desplegar ahora: gh workflow run deploy -R $OWNER/$REPO"
else
  echo "gh sin sesión: cargá a mano en GitHub → Settings → Secrets and variables → Actions → Variables:"
  printf '    %s\n' "GCP_PROJECT_ID=$PROJECT_ID" "GCP_REGION=$REGION" "GCP_WIF_PROVIDER=$WIF" \
    "GCP_DEPLOYER_SA=$DEPLOYER_SA" "GCP_RUNTIME_SA=$RUNTIME_SA" "GCP_AR_REPO=$AR_REPO"
fi
