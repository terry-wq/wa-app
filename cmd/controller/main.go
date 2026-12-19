package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/robfig/cron/v3"

	"wa-monitor-termux/internal/config"
	"wa-monitor-termux/internal/db"
	"wa-monitor-termux/internal/system"
	"wa-monitor-termux/internal/telegram"
)

type Controller struct {
	cfg      *config.Config
	store    *db.Store
	bot      *tgbotapi.BotAPI
	updateMu sync.Mutex
}

type pm2Process struct {
	Name   string `json:"name"`
	PID    int    `json:"pid"`
	PM2Env struct {
		Status      string `json:"status"`
		PMUptime    int64  `json:"pm_uptime"`
		RestartTime int    `json:"restart_time"`
	} `json:"pm2_env"`
	Monit struct {
		Memory int64   `json:"memory"`
		CPU    float64 `json:"cpu"`
	} `json:"monit"`
}

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("[FATAL] Error cargando configuración: %v", err)
	}
	ensureTermuxEnv()

	store, err := db.Open(cfg.HistoryDBPath)
	if err != nil {
		log.Fatalf("[FATAL] Error abriendo historial.db: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			log.Printf("[WARN] Error cerrando historial.db: %v", err)
		}
	}()

	bot, err := tgbotapi.NewBotAPI(cfg.TelegramBotToken)
	if err != nil {
		log.Fatalf("[FATAL] Error iniciando bot Telegram: %v", err)
	}
	log.Printf("[TG] Bot autorizado como @%s (Admin ID: %d)\n", bot.Self.UserName, cfg.AdminChatID)

	ctrl := &Controller{
		cfg:   cfg,
		store: store,
		bot:   bot,
	}

	// Cron diario a las 23:55 hora local
	cronScheduler := cron.New(cron.WithLocation(time.Local))
	_, err = cronScheduler.AddFunc("55 23 * * *", func() {
		log.Println("[CRON] Generando reporte diario automático (23:55)...")
		report, err := ctrl.buildStatsMessage("📅 <b>Reporte Diario Automático (23:55)</b>")
		if err != nil {
			ctrl.replyHTML(fmt.Sprintf("⚠️ Error generando reporte diario: <code>%s</code>", html.EscapeString(err.Error())))
			return
		}
		ctrl.replyHTML(report)
	})
	if err != nil {
		log.Fatalf("[FATAL] Error registrando tarea cron: %v", err)
	}
	cronScheduler.Start()
	defer cronScheduler.Stop()

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	go ctrl.startBatteryWatcher(bgCtx)

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60
	updates := bot.GetUpdatesChan(u)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	ctrl.replyHTML("🎛️ <b>tg-controller iniciado</b> y escuchando comandos.")

	for {
		select {
		case sig := <-sigChan:
			log.Printf("[SYS] Señal recibida (%v). Apagando tg-controller...\n", sig)
			bgCancel()
			bot.StopReceivingUpdates()
			return

		case update, ok := <-updates:
			if !ok {
				return
			}
			if update.Message == nil {
				continue
			}

			// Permite /id únicamente si lo envía el administrador para obtener el ID de un grupo (ej. grupo Estados)
			isFromAdmin := update.Message.From != nil && update.Message.From.ID == cfg.AdminChatID
			if update.Message.Chat.ID != cfg.AdminChatID {
				if isFromAdmin && update.Message.IsCommand() && strings.EqualFold(update.Message.Command(), "id") {
					go ctrl.cmdChatID(update.Message)
					continue
				}
				log.Printf("[SEC] Acceso ignorado de ChatID=%d UserID=%d\n",
					update.Message.Chat.ID,
					func() int64 {
						if update.Message.From != nil {
							return update.Message.From.ID
						}
						return 0
					}(),
				)
				continue
			}

			if update.Message.IsCommand() {
				go ctrl.handleCommand(update.Message)
			}
		}
	}
}

func (c *Controller) handleCommand(msg *tgbotapi.Message) {
	cmd := strings.ToLower(msg.Command())

	switch cmd {
	case "start", "help":
		c.replyHTML(c.helpText())

	case "estado":
		c.cmdEstado()

	case "reiniciar":
		c.cmdPM2Action("restart", "🔄 <b>wa-worker reiniciado</b> correctamente.")

	case "detener":
		c.cmdPM2Action("stop", "🛑 <b>wa-worker detenido</b> correctamente.")

	case "iniciar":
		c.cmdIniciar()

	case "stats":
		report, err := c.buildStatsMessage("📊 <b>Estadísticas del Monitor WhatsApp</b>")
		if err != nil {
			c.replyHTML(fmt.Sprintf("❌ Error consultando estadísticas: <code>%s</code>", html.EscapeString(err.Error())))
			return
		}
		c.replyHTML(report)

	case "equipo", "sistema", "bateria":
		c.cmdEquipo()

	case "id":
		c.cmdChatID(msg)

	case "actualizar":
		c.cmdActualizar()

	default:
		c.replyHTML("❓ Comando no reconocido. Usa /help para ver el menú.")
	}
}

func (c *Controller) helpText() string {
	return "🤖 <b>Panel de Control WhatsApp (Termux)</b>\n\n" +
		"/estado — Estado de <code>wa-worker</code> en PM2 (uptime y RAM)\n" +
		"/equipo — Batería, RAM, almacenamiento, CPU y uptime del teléfono\n" +
		"/iniciar — Inicia <code>wa-worker</code> en PM2\n" +
		"/detener — Detiene <code>wa-worker</code> en PM2\n" +
		"/reiniciar — Reinicia <code>wa-worker</code> en PM2\n" +
		"/stats — Estadísticas del día, histórico, estados y fotos de perfil\n" +
		"/id — Muestra el ID de este chat/grupo (útil para <code>STATUS_GROUP_ID</code>, <code>PROFILE_GROUP_ID</code> y <code>MESSAGES_GROUP_ID</code>)\n" +
		"/actualizar — Actualiza <code>whatsmeow</code>, recompila y reinicia <code>wa-worker</code>\n" +
		"/help — Muestra este menú"
}

func (c *Controller) cmdEstado() {
	out, err := c.runCmd(15*time.Second, "pm2", "jlist")
	if err != nil {
		c.replyHTML(fmt.Sprintf("❌ Error ejecutando <code>pm2 jlist</code>:\n<pre>%s</pre>", html.EscapeString(out)))
		return
	}

	var procs []pm2Process
	if err := json.Unmarshal([]byte(extractJSONArray(out)), &procs); err != nil {
		c.replyHTML(fmt.Sprintf("❌ Error parseando salida de PM2:\n<pre>%s</pre>", html.EscapeString(err.Error())))
		return
	}

	var target *pm2Process
	for i := range procs {
		if procs[i].Name == c.cfg.PM2WorkerName {
			target = &procs[i]
			break
		}
	}

	if target == nil {
		c.replyHTML(fmt.Sprintf("⚠️ El proceso <code>%s</code> no está registrado en PM2. Usa /iniciar.", html.EscapeString(c.cfg.PM2WorkerName)))
		return
	}

	statusEmoji := "🔴"
	if target.PM2Env.Status == "online" {
		statusEmoji = "🟢"
	}

	uptimeStr := "0s"
	if target.PM2Env.Status == "online" && target.PM2Env.PMUptime > 0 {
		uptime := time.Since(time.UnixMilli(target.PM2Env.PMUptime)).Round(time.Second)
		uptimeStr = formatDuration(uptime)
	}

	memBytes := target.Monit.Memory
	if memBytes == 0 && target.PID > 0 {
		memBytes = readProcRSS(target.PID)
	}

	text := fmt.Sprintf(
		"%s <b>Estado de %s</b>\n\n"+
			"• <b>Estado:</b> <code>%s</code>\n"+
			"• <b>PID:</b> <code>%d</code>\n"+
			"• <b>Uptime:</b> <code>%s</code>\n"+
			"• <b>Memoria RAM:</b> <code>%s</code>\n"+
			"• <b>Reinicios:</b> <code>%d</code>",
		statusEmoji,
		html.EscapeString(target.Name),
		html.EscapeString(target.PM2Env.Status),
		target.PID,
		uptimeStr,
		telegram.FormatBytes(memBytes),
		target.PM2Env.RestartTime,
	)
	c.replyHTML(text)
}

func (c *Controller) cmdPM2Action(action, successMsg string) {
	out, err := c.runCmd(20*time.Second, "pm2", action, c.cfg.PM2WorkerName)
	if err != nil {
		c.replyHTML(fmt.Sprintf("❌ Error ejecutando <code>pm2 %s %s</code>:\n<pre>%s</pre>",
			action, html.EscapeString(c.cfg.PM2WorkerName), html.EscapeString(truncateOutput(out, 1500))))
		return
	}
	c.replyHTML(successMsg)
}

func (c *Controller) cmdIniciar() {
	out, err := c.runCmd(20*time.Second, "pm2", "start", c.cfg.PM2WorkerName)
	if err != nil {
		ecoPath := filepath.Join(c.cfg.ProjectDir, "ecosystem.config.js")
		out2, err2 := c.runCmd(20*time.Second, "pm2", "start", ecoPath, "--only", c.cfg.PM2WorkerName)
		if err2 != nil {
			c.replyHTML(fmt.Sprintf("❌ Error iniciando <code>%s</code>:\n<pre>%s\n%s</pre>",
				html.EscapeString(c.cfg.PM2WorkerName),
				html.EscapeString(truncateOutput(out, 700)),
				html.EscapeString(truncateOutput(out2, 700))))
			return
		}
	}
	c.replyHTML("▶️ <b>wa-worker iniciado</b> correctamente.")
}

func (c *Controller) buildStatsMessage(title string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := c.store.GetStats(ctx, c.cfg.MediaDir)
	if err != nil {
		return "", err
	}

	now := time.Now().In(time.Local).Format("02/01/2006 15:04:05")
	return fmt.Sprintf(
		"%s\n"+
			"────────────────────\n"+
			"📆 <b>Resumen de Hoy</b>\n"+
			"• Mensajes guardados: <b>%d</b>\n"+
			"• Archivos descargados: <b>%d</b>\n"+
			"• Ver una sola vez: <b>%d</b>\n"+
			"• Mensajes editados: <b>%d</b>\n"+
			"• Eliminados interceptados: <b>%d</b>\n"+
			"• Estados guardados: <b>%d</b>\n\n"+
			"🗄️ <b>Histórico Total</b>\n"+
			"• Mensajes guardados: <b>%d</b>\n"+
			"• Archivos descargados: <b>%d</b>\n"+
			"• Ver una sola vez: <b>%d</b>\n"+
			"• Mensajes editados: <b>%d</b>\n"+
			"• Eliminados interceptados: <b>%d</b>\n"+
			"• Estados guardados: <b>%d</b>\n\n"+
			"🖼️ <b>Fotos de Perfil</b>\n"+
			"• Personas monitoreadas: <b>%d</b>\n"+
			"• Cambios / capturas hoy: <b>%d</b>\n"+
			"• Historial total guardado: <b>%d</b>\n\n"+
			"💾 <b>Almacenamiento Multimedia</b>\n"+
			"• Espacio ocupado: <b>%s</b> (%d archivos)\n\n"+
			"🕒 <i>Actualizado: %s</i>",
		title,
		st.TodayMessages,
		st.TodayFiles,
		st.TodayViewOnce,
		st.TodayEdited,
		st.TodayDeleted,
		st.TodayStatuses,
		st.TotalMessages,
		st.TotalFiles,
		st.TotalViewOnce,
		st.TotalEdited,
		st.TotalDeleted,
		st.TotalStatuses,
		st.TrackedContacts,
		st.TodayProfileChanges,
		st.TotalProfileChanges,
		telegram.FormatBytes(st.MediaDiskBytes),
		st.MediaDiskFiles,
		now,
	), nil
}

func (c *Controller) cmdChatID(src *tgbotapi.Message) {
	text := fmt.Sprintf(
		"🆔 <b>ID de este chat:</b> <code>%d</code>\n\n"+
			"Si es un grupo con <b>Temas/Topics</b> activados y el bot como administrador, agrega en <code>.env</code>:\n"+
			"• Para Estados: <code>STATUS_GROUP_ID=\"%d\"</code>\n"+
			"• Para Fotos de Perfil: <code>PROFILE_GROUP_ID=\"%d\"</code>\n"+
			"• Para Mensajes (borrados, editados y movimientos de grupos): <code>MESSAGES_GROUP_ID=\"%d\"</code>",
		src.Chat.ID,
		src.Chat.ID,
		src.Chat.ID,
		src.Chat.ID,
	)
	reply := tgbotapi.NewMessage(src.Chat.ID, text)
	reply.ParseMode = tgbotapi.ModeHTML
	reply.ReplyToMessageID = src.MessageID
	_, _ = c.bot.Send(reply)
}

func (c *Controller) cmdActualizar() {
	if !c.updateMu.TryLock() {
		c.replyHTML("⏳ Ya hay una actualización en progreso. Espera a que termine.")
		return
	}
	defer c.updateMu.Unlock()

	c.replyHTML("⚙️ <b>Iniciando actualización de whatsmeow...</b>\n1/4 Actualizando dependencia <code>go.mau.fi/whatsmeow</code>...")

	outGet, err := c.runCmd(3*time.Minute, "go", "get", "-u", "go.mau.fi/whatsmeow")
	if err != nil {
		c.replyHTML(fmt.Sprintf("❌ Error en <code>go get -u go.mau.fi/whatsmeow</code>:\n<pre>%s</pre>",
			html.EscapeString(truncateOutput(outGet, 2500))))
		return
	}

	outTidy, err := c.runCmd(2*time.Minute, "go", "mod", "tidy")
	if err != nil {
		c.replyHTML(fmt.Sprintf("❌ Error en <code>go mod tidy</code>:\n<pre>%s</pre>",
			html.EscapeString(truncateOutput(outTidy, 2500))))
		return
	}

	c.replyHTML("🔨 2/4 Recompilando binario <code>bin/wa-worker</code> (CGO_ENABLED=0)...")

	tmpBin := filepath.Join(c.cfg.ProjectDir, "bin", "wa-worker.new")
	finalBin := filepath.Join(c.cfg.ProjectDir, "bin", "wa-worker")
	_ = os.MkdirAll(filepath.Dir(finalBin), 0o750)

	outBuild, err := c.runCmdWithEnv(
		5*time.Minute,
		[]string{"CGO_ENABLED=0"},
		"go", "build", "-ldflags=-s -w", "-o", tmpBin, "./cmd/worker",
	)
	if err != nil {
		_ = os.Remove(tmpBin)
		c.replyHTML(fmt.Sprintf("❌ Error compilando <code>wa-worker</code>:\n<pre>%s</pre>",
			html.EscapeString(truncateOutput(outBuild, 2500))))
		return
	}

	if err := os.Rename(tmpBin, finalBin); err != nil {
		_ = os.Remove(tmpBin)
		c.replyHTML(fmt.Sprintf("❌ Error reemplazando binario: <code>%s</code>", html.EscapeString(err.Error())))
		return
	}

	c.replyHTML("🔄 3/4 Reiniciando <code>wa-worker</code> en PM2...")

	outPM2, err := c.runCmd(25*time.Second, "pm2", "restart", c.cfg.PM2WorkerName)
	if err != nil {
		c.replyHTML(fmt.Sprintf("⚠️ Binario compilado, pero falló <code>pm2 restart</code>:\n<pre>%s</pre>",
			html.EscapeString(truncateOutput(outPM2, 1500))))
		return
	}

	c.replyHTML("✅ <b>4/4 Actualización completada con éxito.</b>\n<code>wa-worker</code> fue compilado con la última versión de <code>whatsmeow</code> y reiniciado.")
}

func (c *Controller) runCmd(timeout time.Duration, name string, args ...string) (string, error) {
	return c.runCmdWithEnv(timeout, nil, name, args...)
}

func (c *Controller) runCmdWithEnv(timeout time.Duration, extraEnv []string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = c.cfg.ProjectDir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}

	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (c *Controller) replyHTML(text string) {
	msg := tgbotapi.NewMessage(c.cfg.AdminChatID, text)
	msg.ParseMode = tgbotapi.ModeHTML
	msg.DisableWebPagePreview = true
	if _, err := c.bot.Send(msg); err != nil {
		log.Printf("[ERR] Error enviando respuesta Telegram: %v\n", err)
	}
}

func extractJSONArray(s string) string {
	start := strings.Index(s, "[")
	end := strings.LastIndex(s, "]")
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

func readProcRSS(pid int) int64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, err := strconv.ParseInt(fields[1], 10, 64)
				if err == nil {
					return kb * 1024
				}
			}
		}
	}
	return 0
}

func formatDuration(d time.Duration) string {
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	mins := int(d.Minutes()) % 60
	secs := int(d.Seconds()) % 60
	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm %ds", days, hours, mins, secs)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm %ds", hours, mins, secs)
	}
	if mins > 0 {
		return fmt.Sprintf("%dm %ds", mins, secs)
	}
	return fmt.Sprintf("%ds", secs)
}

func truncateOutput(s string, max int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "\n... (salida truncada)"
}

func (c *Controller) cmdEquipo() {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	st := system.GetDeviceStats(ctx, c.cfg.DataDir)

	var b strings.Builder
	b.WriteString("📱 <b>Estado del Equipo (Termux)</b>\n")
	b.WriteString("────────────────────\n")

	if st.DeviceModel != "" {
		ver := ""
		if st.AndroidVersion != "" {
			ver = fmt.Sprintf(" (Android %s)", st.AndroidVersion)
		}
		b.WriteString(fmt.Sprintf("📲 <b>Dispositivo:</b> %s%s\n", html.EscapeString(st.DeviceModel), html.EscapeString(ver)))
	}
	if st.Uptime > 0 {
		b.WriteString(fmt.Sprintf("⏱️ <b>Encendido hace:</b> %s\n", formatDuration(st.Uptime.Round(time.Second))))
	}

	b.WriteString("\n")
	if st.Battery.Available {
		batIcon := "🔋"
		if st.Battery.IsChargingOrPlugged() {
			batIcon = "⚡"
		} else if st.Battery.Percentage <= c.cfg.BatteryCriticalThreshold {
			batIcon = "🪫"
		}
		b.WriteString(fmt.Sprintf("%s <b>Batería:</b> <b>%d%%</b> — %s\n",
			batIcon,
			st.Battery.Percentage,
			html.EscapeString(system.FormatBatteryStatusES(st.Battery.Status)),
		))
		b.WriteString(fmt.Sprintf("🔌 <b>Alimentación:</b> %s\n", html.EscapeString(system.FormatPluggedES(st.Battery.Plugged))))
		if st.Battery.Temperature > 0 {
			b.WriteString(fmt.Sprintf("🌡️ <b>Temperatura:</b> %.1f °C | Salud: %s\n",
				st.Battery.Temperature,
				html.EscapeString(system.FormatHealthES(st.Battery.Health)),
			))
		}
	} else {
		b.WriteString("🔋 <b>Batería:</b> No disponible (instala <code>pkg install termux-api</code> y la app <b>Termux:API</b> de F-Droid)\n")
	}

	b.WriteString("\n")
	if st.RAMTotalBytes > 0 {
		ramPct := float64(st.RAMUsedBytes) * 100 / float64(st.RAMTotalBytes)
		b.WriteString(fmt.Sprintf("🧠 <b>Memoria RAM:</b> %s / %s (%.1f%%)\n   • Libre disponible: %s\n",
			telegram.FormatBytes(int64(st.RAMUsedBytes)),
			telegram.FormatBytes(int64(st.RAMTotalBytes)),
			ramPct,
			telegram.FormatBytes(int64(st.RAMAvailableBytes)),
		))
	}

	if st.DiskTotalBytes > 0 {
		diskPct := float64(st.DiskUsedBytes) * 100 / float64(st.DiskTotalBytes)
		b.WriteString(fmt.Sprintf("💾 <b>Almacenamiento:</b> %s / %s (%.1f%%)\n   • Espacio libre: %s\n",
			telegram.FormatBytes(int64(st.DiskUsedBytes)),
			telegram.FormatBytes(int64(st.DiskTotalBytes)),
			diskPct,
			telegram.FormatBytes(int64(st.DiskFreeBytes)),
		))
	}

	b.WriteString(fmt.Sprintf("⚙️ <b>CPU:</b> %d núcleos | Carga: %s\n", st.CPUCores, html.EscapeString(st.LoadAvg)))
	b.WriteString(fmt.Sprintf("\n🕒 <i>Actualizado: %s</i>", time.Now().In(time.Local).Format("02/01/2006 15:04:05")))

	c.replyHTML(b.String())
}

func (c *Controller) startBatteryWatcher(ctx context.Context) {
	interval := time.Duration(c.cfg.BatteryCheckIntervalMin) * time.Minute
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var (
		lowAlerted      bool
		criticalAlerted bool
		lastAlertAt     time.Time
	)

	checkBattery := func() {
		bCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		bat := system.GetBatteryInfo(bCtx)
		cancel()

		if !bat.Available {
			return
		}

		// Si está conectado al cargador o subió por encima del umbral + 5%, reiniciar alertas
		if bat.IsChargingOrPlugged() {
			if lowAlerted || criticalAlerted {
				c.replyHTML(fmt.Sprintf(
					"🔌 <b>Cargador conectado</b>\n────────────────────\n⚡ Batería al <b>%d%%</b> (%s).",
					bat.Percentage,
					html.EscapeString(system.FormatPluggedES(bat.Plugged)),
				))
			}
			lowAlerted = false
			criticalAlerted = false
			lastAlertAt = time.Time{}
			return
		}

		if bat.Percentage > c.cfg.BatteryLowThreshold+5 {
			lowAlerted = false
			criticalAlerted = false
			lastAlertAt = time.Time{}
			return
		}

		// Alerta crítica (<= 10% por defecto)
		if bat.Percentage <= c.cfg.BatteryCriticalThreshold {
			if !criticalAlerted || time.Since(lastAlertAt) >= 15*time.Minute {
				criticalAlerted = true
				lowAlerted = true
				lastAlertAt = time.Now()
				c.replyHTML(fmt.Sprintf(
					"🪫 <b>BATERÍA CRÍTICA (%d%%)</b>\n────────────────────\n"+
						"⚠️ El dispositivo está desconectado y a punto de apagarse.\n"+
						"🌡️ Temperatura: %.1f °C\n\n"+
						"Conecta el cargador cuanto antes para evitar que se detenga el monitor de WhatsApp.",
					bat.Percentage,
					bat.Temperature,
				))
			}
			return
		}

		// Alerta baja (<= 20% por defecto)
		if bat.Percentage <= c.cfg.BatteryLowThreshold {
			if !lowAlerted || time.Since(lastAlertAt) >= 30*time.Minute {
				lowAlerted = true
				lastAlertAt = time.Now()
				c.replyHTML(fmt.Sprintf(
					"🔋 <b>BATERÍA BAJA (%d%%)</b>\n────────────────────\n"+
						"🔌 Estado: Desconectado del cargador.\n"+
						"🌡️ Temperatura: %.1f °C\n\n"+
						"Se recomienda conectar el teléfono a la corriente.",
					bat.Percentage,
					bat.Temperature,
				))
			}
		}
	}

	// Primera revisión 30 segundos después de arrancar
	select {
	case <-time.After(30 * time.Second):
		checkBattery()
	case <-ctx.Done():
		return
	}

	for {
		select {
		case <-ticker.C:
			checkBattery()
		case <-ctx.Done():
			return
		}
	}
}

func ensureTermuxEnv() {
	home := os.Getenv("HOME")
	if home == "" {
		home = "/data/data/com.termux/files/home"
	}
	prefix := os.Getenv("PREFIX")
	if prefix == "" {
		prefix = "/data/data/com.termux/files/usr"
	}
	pnpmHome := os.Getenv("PNPM_HOME")
	if pnpmHome == "" {
		pnpmHome = filepath.Join(home, ".local", "share", "pnpm")
		_ = os.Setenv("PNPM_HOME", pnpmHome)
	}

	extraPaths := []string{
		pnpmHome,
		filepath.Join(home, ".local", "share", "pnpm"),
		filepath.Join(prefix, "bin"),
		filepath.Join(home, "go", "bin"),
	}

	curPath := os.Getenv("PATH")
	for _, p := range extraPaths {
		if p != "" && !strings.Contains(curPath, p) {
			if curPath == "" {
				curPath = p
			} else {
				curPath = p + string(os.PathListSeparator) + curPath
			}
		}
	}
	_ = os.Setenv("PATH", curPath)
}
