#!/data/data/com.termux/files/usr/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

export PNPM_HOME="${PNPM_HOME:-$HOME/.local/share/pnpm}"
export PATH="$PNPM_HOME:$HOME/.local/share/pnpm:$PATH"

cd "$PROJECT_DIR"

echo "==> Actualizando go.mau.fi/whatsmeow..."
go get -u go.mau.fi/whatsmeow
go mod tidy

echo "==> Recompilando wa-worker..."
CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/wa-worker.new ./cmd/worker
mv bin/wa-worker.new bin/wa-worker
chmod +x bin/wa-worker

echo "==> Reiniciando wa-worker en PM2..."
pm2 restart wa-worker

echo "==> Actualización completada."
