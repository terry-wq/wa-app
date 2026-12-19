#!/data/data/com.termux/files/usr/bin/sh

export HOME="/data/data/com.termux/files/home"
export PREFIX="/data/data/com.termux/files/usr"
PROJECT_DIR="$HOME/wa-monitor-termux"
LOG_FILE="$HOME/termux-boot-wa.log"

exec >> "$LOG_FILE" 2>&1
echo "========================================"
echo "Inicio Termux:Boot: $(date)"

# Cargar entorno completo de Termux (PATH, LD_LIBRARY_PATH, TMPDIR, etc.)
if [ -f "$PREFIX/etc/profile" ]; then
  . "$PREFIX/etc/profile"
fi

# Cargar .bashrc / .profile del usuario si existen (donde pnpm setup suele definir PNPM_HOME)
if [ -f "$HOME/.profile" ]; then
  . "$HOME/.profile"
fi
if [ -f "$HOME/.bashrc" ]; then
  . "$HOME/.bashrc"
fi

export PNPM_HOME="${PNPM_HOME:-$HOME/.local/share/pnpm}"
export PATH="$PNPM_HOME:$HOME/.local/share/pnpm:$PREFIX/bin:$HOME/go/bin:$PATH"
export TMPDIR="$PREFIX/tmp"
export PM2_HOME="$HOME/.pm2"

# Respaldo adicional si pnpm usa otro directorio global
if ! command -v pm2 >/dev/null 2>&1 && command -v pnpm >/dev/null 2>&1; then
  PNPM_BIN="$(pnpm bin -g 2>/dev/null || true)"
  if [ -n "$PNPM_BIN" ]; then
    export PATH="$PNPM_BIN:$PATH"
  fi
fi

mkdir -p "$TMPDIR" "$PROJECT_DIR/logs"

# Mantener CPU activa con la pantalla apagada
termux-wake-lock || echo "WARN: termux-wake-lock fallo (revisa permiso de notificaciones en Android 13+)"

# Esperar a que Android termine de levantar red/almacenamiento tras el reinicio
sleep 20

if [ ! -d "$PROJECT_DIR" ]; then
  echo "ERROR: No existe el directorio $PROJECT_DIR"
  exit 1
fi

cd "$PROJECT_DIR" || exit 1

echo "PNPM_HOME=$PNPM_HOME"
echo "PATH=$PATH"
echo "Node=$(command -v node || echo NO) | PNPM=$(command -v pnpm || echo NO) | PM2=$(command -v pm2 || echo NO)"

if ! command -v pm2 >/dev/null 2>&1; then
  echo "ERROR: pm2 no encontrado en PATH ni en PNPM_HOME ($PNPM_HOME)."
  exit 1
fi

if [ -s "$PM2_HOME/dump.pm2" ]; then
  echo "Ejecutando pm2 resurrect..."
  pm2 resurrect || true
fi

# Verificar si ambos procesos quedaron arriba; si no, iniciar desde ecosystem.config.js
WA_PID="$(pm2 pid wa-worker 2>/dev/null | tr -d '[:space:]')"
TG_PID="$(pm2 pid tg-controller 2>/dev/null | tr -d '[:space:]')"

if [ -z "$WA_PID" ] || [ "$WA_PID" = "0" ] || [ -z "$TG_PID" ] || [ "$TG_PID" = "0" ]; then
  echo "Procesos faltantes (WA=$WA_PID, TG=$TG_PID). Iniciando ecosystem.config.js..."
  pm2 start "$PROJECT_DIR/ecosystem.config.js"
  pm2 save || true
fi

pm2 status
echo "Fin Termux:Boot: $(date)"
