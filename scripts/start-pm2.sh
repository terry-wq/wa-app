#!/data/data/com.termux/files/usr/bin/bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

export PNPM_HOME="${PNPM_HOME:-$HOME/.local/share/pnpm}"
export PATH="$PNPM_HOME:$HOME/.local/share/pnpm:$PATH"

cd "$PROJECT_DIR"

if [ ! -f ".env" ]; then
  echo "ERROR: No existe .env. Copia .env.example a .env y configura TELEGRAM_BOT_TOKEN y ADMIN_CHAT_ID."
  exit 1
fi

if [ -f "package.json" ] && grep -q '"type": "module"' package.json; then
  echo "==> Eliminando package.json del wrapper web para que PM2 cargue ecosystem.config.js..."
  rm -rf package.json bun.lock vite.config.ts tsconfig.json index.html metadata.json src
fi

if [ ! -x "bin/wa-worker" ] || [ ! -x "bin/tg-controller" ]; then
  echo "==> Binarios no encontrados en bin/, compilando primero..."
  bash "$PROJECT_DIR/scripts/build.sh"
fi

pm2 start ecosystem.config.js
pm2 save
pm2 status
