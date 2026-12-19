package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
	_ "modernc.org/sqlite"

	"wa-monitor-termux/internal/config"
	"wa-monitor-termux/internal/db"
	"wa-monitor-termux/internal/telegram"
	"wa-monitor-termux/internal/whatsapp"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("[FATAL] Error cargando configuración: %v", err)
	}

	notifier, err := telegram.NewNotifier(cfg.TelegramBotToken, cfg.AdminChatID, cfg.StatusGroupID, cfg.ProfileGroupID, cfg.MessagesGroupID, nil)
	if err != nil {
		log.Fatalf("[FATAL] Error inicializando notificador Telegram: %v", err)
	}

	historyStore, err := db.Open(cfg.HistoryDBPath)
	if err != nil {
		_ = notifier.SendAlert("Error Crítico SQLite", fmt.Sprintf("No se pudo abrir historial.db: %v", err))
		log.Fatalf("[FATAL] Error abriendo historial.db: %v", err)
	}
	notifier.SetStore(historyStore)
	defer func() {
		if err := historyStore.Close(); err != nil {
			log.Printf("[WARN] Error cerrando historial.db: %v", err)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dbLog := waLog.Stdout("WhatsmeowDB", "WARN", true)
	sessionDSN := db.BuildDSN(cfg.SessionDBPath)
	container, err := sqlstore.New(ctx, "sqlite", sessionDSN, dbLog)
	if err != nil {
		_ = notifier.SendAlert("Error Crítico SessionDB", fmt.Sprintf("No se pudo inicializar session.db: %v", err))
		log.Fatalf("[FATAL] Error inicializando sqlstore: %v", err)
	}

	deviceStore, err := container.GetFirstDevice(ctx)
	if err != nil {
		_ = notifier.SendAlert("Error Crítico DeviceStore", fmt.Sprintf("No se pudo obtener dispositivo de sesión: %v", err))
		log.Fatalf("[FATAL] Error en GetFirstDevice: %v", err)
	}

	clientLog := waLog.Stdout("WhatsApp", "INFO", true)
	client := whatsmeow.NewClient(deviceStore, clientLog)

	profileInterval := time.Duration(cfg.ProfileSyncIntervalHours) * time.Hour
	waHandler := whatsapp.NewHandler(client, historyStore, notifier, cfg.MediaDir, cfg.StatusDir, cfg.ProfileDir, profileInterval)
	waHandler.SetContext(ctx)
	client.AddEventHandler(waHandler.HandleEvent)

	if client.Store.ID == nil {
		qrChan, err := client.GetQRChannel(ctx)
		if err != nil {
			_ = notifier.SendAlert("Error Obteniendo QR", fmt.Sprintf("GetQRChannel falló: %v", err))
			log.Fatalf("[FATAL] Error en GetQRChannel: %v", err)
		}

		if err := client.Connect(); err != nil {
			_ = notifier.SendAlert("Error Conectando WhatsApp", fmt.Sprintf("client.Connect() falló: %v", err))
			log.Fatalf("[FATAL] Error conectando: %v", err)
		}

		go func() {
			for evt := range qrChan {
				switch evt.Event {
				case "code":
					fmt.Println("\n========== ESCANEA ESTE CÓDIGO QR EN WHATSAPP ==========")
					qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
					fmt.Println("========================================================")
					waHandler.NotifyQRRequired()
				case "success":
					log.Println("[WA] Emparejamiento por QR completado exitosamente.")
					_ = notifier.SendAlert("WhatsApp Vinculado", "El código QR fue escaneado y la sesión está activa.")
				case "timeout":
					log.Println("[WA] Tiempo de espera de QR agotado.")
					_ = notifier.SendAlert("QR Expirado", "El tiempo para escanear el código QR expiró. Reinicia wa-worker (/reiniciar) cuando estés listo para escanear.")
				default:
					log.Printf("[WA] Evento QR: %s (err=%v)\n", evt.Event, evt.Error)
				}
			}
		}()
	} else {
		if err := client.Connect(); err != nil {
			_ = notifier.SendAlert("Error Crítico de Conexión", fmt.Sprintf("No se pudo conectar la sesión existente: %v", err))
			log.Fatalf("[FATAL] Error conectando sesión existente: %v", err)
		}
		_ = notifier.SendHTML("🟢 <b>wa-worker iniciado</b> y conectado con sesión existente.")
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	sig := <-sigChan
	log.Printf("[SYS] Señal recibida (%v). Cerrando wa-worker de forma segura...\n", sig)

	client.Disconnect()
	cancel()
}
