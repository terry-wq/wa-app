# Directorio de binarios compilados (`bin/`)

Este directorio almacena los **ejecutables compilados de Go** usados por PM2 (`ecosystem.config.js`):

- `bin/wa-worker` (compilado desde `cmd/worker/main.go`)
- `bin/tg-controller` (compilado desde `cmd/controller/main.go`)

> Los binarios no se incluyen precompilados porque deben compilarse para tu arquitectura ARM64 en Termux ejecutando `./scripts/build.sh` o `./scripts/setup-termux.sh`.
> Los scripts de automatización (`.sh`) se encuentran en `scripts/` y `termux-boot/`.
