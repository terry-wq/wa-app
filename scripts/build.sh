#!/data/data/com.termux/files/usr/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

cd "$PROJECT_DIR"
mkdir -p bin

if [ ! -f "go.sum" ]; then
  echo "==> Resolviendo dependencias Go iniciales (go.sum no encontrado)..."
  go get -u go.mau.fi/whatsmeow
  go mod tidy
fi

echo "==> Compilando bin/wa-worker (CGO_ENABLED=0)..."
CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/wa-worker ./cmd/worker

echo "==> Compilando bin/tg-controller (CGO_ENABLED=0)..."
CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/tg-controller ./cmd/controller

chmod +x bin/wa-worker bin/tg-controller
echo "==> Binarios listos en $PROJECT_DIR/bin/"
