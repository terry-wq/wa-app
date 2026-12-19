# WA Monitor Termux (Go + whatsmeow + SQLite WAL + Telegram + PM2)

Sistema de respaldo y monitoreo de WhatsApp 24/7 para **Termux (Android ARM64)** dividido en dos binarios independientes (`bin/wa-worker` y `bin/tg-controller`).

## Organización de carpetas

- `cmd/worker` y `cmd/controller`: Código fuente de los dos procesos Go.
- `internal/`: Módulos compartidos (`config`, `db`, `telegram`, `whatsapp`).
- `bin/`: Carpeta donde se compilan los ejecutables de Go (`bin/wa-worker` y `bin/tg-controller`) que ejecuta PM2 en `ecosystem.config.js`.
- `scripts/`: Scripts `.sh` de instalación, compilación, actualización y arranque PM2.
- `termux-boot/start.sh`: Script de auto-arranque para copiar en `~/.termux/boot/start.sh`.
- `data/` y `logs/`: Bases de datos SQLite (`session.db`, `historial.db`), archivos multimedia (`data/media/`) y logs de PM2.

## Scripts disponibles

- `scripts/setup-termux.sh`: Instala `golang`, `nodejs-lts`, `git`, `pnpm` y `pm2` (`pnpm add -g pm2`), descarga dependencias, compila los binarios en `bin/` e instala `~/.termux/boot/start.sh`.
- `scripts/build.sh`: Compila `bin/wa-worker` y `bin/tg-controller` con `CGO_ENABLED=0`.
- `scripts/update-worker.sh`: Actualiza `go.mau.fi/whatsmeow`, recompila `bin/wa-worker` y reinicia el servicio en PM2.
- `scripts/start-pm2.sh`: Inicia `ecosystem.config.js` con PM2 y guarda el estado (`pm2 save`).

## Instalación rápida en Termux

```bash
cd ~/wa-monitor-termux
chmod +x scripts/*.sh termux-boot/start.sh
./scripts/setup-termux.sh
```

Luego configura tu `.env`, escanea el QR la primera vez y arranca PM2:

```bash
nano .env                 # Configura TELEGRAM_BOT_TOKEN y ADMIN_CHAT_ID
./bin/wa-worker           # Escanea el código QR y luego presiona Ctrl+C
./scripts/start-pm2.sh    # Inicia wa-worker y tg-controller 24/7
```

## Requisitos obligatorios para Termux:Boot y Batería (F-Droid)

1. Instala **Termux**, **Termux:Boot** y **Termux:API** desde **F-Droid** (misma firma) y el paquete `pkg install -y termux-api` para leer el porcentaje y temperatura de batería desde `/equipo` y enviar alertas automáticas cuando la batería baje del 20% o 10%.
2. Abre la app **Termux:Boot** al menos una vez desde el cajón de apps para que Android registre el evento de arranque.
3. En **Ajustes de Android -> Aplicaciones -> Termux**, **Termux:Boot** y **Termux:API**:
   - Batería: **Sin restricciones** (desactivar optimización de batería).
   - Notificaciones: **Permitidas** (obligatorio en Android 13+ para `termux-wake-lock`).
   - En Android 10+ / MIUI / Samsung: activar **Mostrar sobre otras aplicaciones** e **Inicio automático**.
4. Tras reiniciar el teléfono, revisa el log de arranque con:
   ```bash
   cat ~/termux-boot-wa.log
   ```

## Grupo de Telegram para Estados (Colecciones por contacto)

Telegram no permite que un bot cree grupos nuevos por su cuenta, pero usando un único grupo llamado **Estados** con **Temas (Topics)** activados, el bot crea automáticamente una colección/tema separado por cada contacto y guarda ahí sus estados con detalles y multimedia (además de respaldarlos en `data/historial.db` y `data/media/estados/`).

1. Crea un grupo privado en Telegram llamado **Estados** (solo tú).
2. Entra a los ajustes del grupo → **Editar** → activa **Temas (Topics)**.
3. Agrega tu bot al grupo como **Administrador** con permiso para **Administrar temas** (*Manage Topics*) y enviar mensajes/archivos.
4. Escribe `/id` dentro del grupo **Estados** para que el bot te muestre el ID numérico (ej. `-1001234567890`).
5. Agrégalo en `.env` como `STATUS_GROUP_ID="-1001234567890"` y reinicia el servicio (`pm2 restart all`).

## Grupo de Telegram para Fotos de Perfil (Historial de contactos, chats y miembros de grupos)

El monitor guarda en `data/media/perfiles/` y `data/historial.db` la foto actual y cada cambio o eliminación de foto de perfil de todos tus contactos, personas sin agendar con las que tengas conversación, miembros de grupos y las fotos de perfil de los propios grupos en los que participas.

1. Crea un segundo grupo privado en Telegram llamado **Fotos de Perfil** (solo tú).
2. Entra a los ajustes del grupo → **Editar** → activa **Temas (Topics)**.
3. Agrega tu bot al grupo como **Administrador** con permiso para **Administrar temas** (*Manage Topics*) y enviar mensajes/fotos.
4. Escribe `/id` dentro del grupo **Fotos de Perfil** para obtener su ID (ej. `-1009876543210`).
5. Agrégalo en `.env` como `PROFILE_GROUP_ID="-1009876543210"` (opcionalmente `PROFILE_SYNC_INTERVAL_HOURS="6"`), recompila si hiciste cambios y reinicia con `pm2 restart all`.

## Grupo de Telegram para Mensajes Interceptados y Grupos (Borrados, Editados, Altas/Bajas)

Permite organizar automáticamente en temas separados por contacto o por grupo de WhatsApp todos los mensajes eliminados, editados, "ver una sola vez" y los avisos de integrantes agregados, que salieron o fueron eliminados de grupos.

1. Crea un tercer grupo privado en Telegram llamado **Mensajes** (solo tú) con **Temas (Topics)** activados.
2. Agrega tu bot como **Administrador** con permiso para **Administrar temas** y enviar mensajes/archivos.
3. Escribe `/id` dentro de ese grupo y agrégalo en `.env` como `MESSAGES_GROUP_ID="-1001122334455"`.
4. Si `MESSAGES_GROUP_ID` no está configurado, esas alertas seguirán llegando directamente al chat privado (`ADMIN_CHAT_ID`).
