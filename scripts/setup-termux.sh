#!/data/data/com.termux/files/usr/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

echo "==> [1/6] Actualizando Termux e instalando dependencias..."
pkg update -y && pkg upgrade -y
pkg install -y golang nodejs-lts git termux-api

echo "==> [2/6] Verificando pnpm e instalando PM2 globalmente con pnpm..."
export PNPM_HOME="${PNPM_HOME:-$HOME/.local/share/pnpm}"
export PATH="$PNPM_HOME:$PATH"
mkdir -p "$PNPM_HOME"

if ! command -v pnpm >/dev/null 2>&1; then
  npm install -g pnpm
fi
pnpm add -g pm2

cd "$PROJECT_DIR"

if [ -f "package.json" ] && [ -f "ecosystem.config.js" ]; then
  echo "==> Limpiando archivos del wrapper web (package.json, src/, etc.)..."
  rm -rf package.json bun.lock vite.config.ts tsconfig.json index.html metadata.json src
fi

echo "==> [3/6] Creando carpetas de datos, binarios y logs..."
mkdir -p data/media/estados data/media/perfiles logs bin

echo "==> [4/6] Descargando última versión de whatsmeow y módulos Go..."
go get -u go.mau.fi/whatsmeow
go mod tidy

echo "==> [5/6] Compilando binarios en bin/ sin CGo..."
bash "$PROJECT_DIR/scripts/build.sh"

echo "==> [6/6] Configurando .env y Termux:Boot..."
if [ ! -f ".env" ]; then
  cp .env.example .env
  echo "    Se creó .env desde .env.example. Edítalo con: nano .env"
fi

mkdir -p "$HOME/.termux/boot"
tr -d '\r' < "$PROJECT_DIR/termux-boot/start.sh" > "$HOME/.termux/boot/start.sh"
chmod 700 "$HOME/.termux/boot/start.sh"
chmod +x "$PROJECT_DIR/termux-boot/start.sh" "$PROJECT_DIR/scripts/"*.sh

echo ""
echo "Instalación completada."
echo "Siguientes pasos:"
echo "  1) nano .env                  # Configura TELEGRAM_BOT_TOKEN y ADMIN_CHAT_ID"
echo "  2) ./bin/wa-worker            # Escanea el código QR y luego presiona Ctrl+C"
echo "  3) ./scripts/start-pm2.sh     # Arranca ambos servicios 24/7 con PM2"
