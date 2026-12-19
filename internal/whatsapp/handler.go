package whatsapp

import (
	"context"
	"fmt"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"wa-monitor-termux/internal/db"
	"wa-monitor-termux/internal/telegram"
)

type cachedGroup struct {
	name      string
	expiresAt time.Time
}

type Handler struct {
	client              *whatsmeow.Client
	store               *db.Store
	notifier            *telegram.Notifier
	mediaDir            string
	statusDir           string
	profileDir          string
	profileSyncInterval time.Duration
	profileHTTP         *http.Client
	profileQueue        chan profileDiscoveryItem
	profileSeen         map[string]bool
	profileSyncMu       sync.Mutex
	profileLoopsStarted bool
	appCtx              context.Context

	mu              sync.Mutex
	wasConnected    bool
	lastQRAlertAt   time.Time
	groupCache      map[string]cachedGroup
	groupJoinNotify map[string]time.Time
}

func NewHandler(client *whatsmeow.Client, store *db.Store, notifier *telegram.Notifier, mediaDir, statusDir, profileDir string, profileSyncInterval time.Duration) *Handler {
	if profileSyncInterval < time.Hour {
		profileSyncInterval = 6 * time.Hour
	}
	return &Handler{
		client:              client,
		store:               store,
		notifier:            notifier,
		mediaDir:            mediaDir,
		statusDir:           statusDir,
		profileDir:          profileDir,
		profileSyncInterval: profileSyncInterval,
		profileHTTP:         &http.Client{Timeout: 30 * time.Second},
		profileQueue:        make(chan profileDiscoveryItem, 512),
		profileSeen:         make(map[string]bool),
		appCtx:              context.Background(),
		groupCache:          make(map[string]cachedGroup),
		groupJoinNotify:     make(map[string]time.Time),
	}
}

func (h *Handler) SetContext(ctx context.Context) {
	if ctx == nil {
		return
	}
	h.mu.Lock()
	h.appCtx = ctx
	h.mu.Unlock()
}

func (h *Handler) NotifyQRRequired() {
	h.mu.Lock()
	defer h.mu.Unlock()

	if time.Since(h.lastQRAlertAt) < 3*time.Minute {
		return
	}
	h.lastQRAlertAt = time.Now()

	go func() {
		err := h.notifier.SendAlert(
			"Se requiere escanear código QR",
			"No hay una sesión activa de WhatsApp en Termux. Abre la consola (pm2 logs wa-worker o ejecuta ./bin/wa-worker) y escanea el código QR mostrado en la terminal.",
		)
		if err != nil {
			log.Printf("[WARN] No se pudo enviar aviso de QR por Telegram: %v", err)
		}
	}()
}

func (h *Handler) HandleEvent(evt interface{}) {
	switch v := evt.(type) {
	case *events.Message:
		h.handleMessage(v)

	case *events.UndecryptableMessage:
		h.handleUndecryptableMessage(v)

	case *events.Picture:
		h.handlePictureEvent(v)

	case *events.Contact:
		h.handleContactEvent(v)

	case *events.PushName:
		h.handlePushNameEvent(v)

	case *events.HistorySync:
		h.handleHistorySync(v)

	case *events.GroupInfo:
		h.handleGroupInfoEvent(v)

	case *events.JoinedGroup:
		h.handleJoinedGroupEvent(v)

	case *events.Connected:
		h.mu.Lock()
		reconnected := h.wasConnected
		h.wasConnected = true
		h.lastQRAlertAt = time.Time{}
		loopCtx := h.appCtx
		h.mu.Unlock()
		if loopCtx == nil {
			loopCtx = context.Background()
		}

		log.Println("[WA] Conectado a WhatsApp correctamente.")
		h.StartProfileLoops(loopCtx)
		if reconnected {
			go func() {
				_ = h.notifier.SendAlert("Conexión Restaurada", "wa-worker se reconectó exitosamente a los servidores de WhatsApp.")
			}()
		}

	case *events.Disconnected:
		log.Println("[WA] Desconectado de WhatsApp (events.Disconnected).")
		go func() {
			_ = h.notifier.SendAlert("Desconexión de WhatsApp", "Se perdió la conexión WebSocket con WhatsApp. El cliente intentará reconectar automáticamente.")
		}()

	case *events.LoggedOut:
		log.Printf("[WA] Sesión cerrada (LoggedOut). Reason=%v OnConnect=%v\n", v.Reason, v.OnConnect)
		go func() {
			_ = h.notifier.SendAlert(
				"Sesión Cerrada",
				fmt.Sprintf("WhatsApp cerró la sesión del dispositivo vinculado (motivo: %v). Será necesario volver a escanear el QR.", v.Reason),
			)
		}()

	case *events.StreamReplaced:
		log.Println("[WA] StreamReplaced: otro proceso o sesión tomó las mismas credenciales.")
		go func() {
			_ = h.notifier.SendAlert(
				"Sesión Reemplazada",
				"Otro cliente se conectó usando la misma sesión de WhatsApp. Verifica que no haya dos instancias de wa-worker activas.",
			)
		}()

	case *events.ConnectFailure:
		log.Printf("[WA] Fallo de conexión: Reason=%v Message=%s\n", v.Reason, v.Message)
		go func() {
			_ = h.notifier.SendAlert(
				"Fallo de Conexión",
				fmt.Sprintf("No se pudo conectar a WhatsApp. Código: %v | Detalle: %s", v.Reason, v.Message),
			)
		}()

	case *events.TemporaryBan:
		log.Printf("[WA] Ban temporal: Code=%v Expire=%v\n", v.Code, v.Expire)
		go func() {
			_ = h.notifier.SendAlert(
				"Suspensión Temporal",
				fmt.Sprintf("WhatsApp reportó una restricción temporal. Código: %v | Expira en: %v", v.Code, v.Expire),
			)
		}()

	case *events.ClientOutdated:
		log.Println("[WA] ClientOutdated: versión de protocolo obsoleta.")
		go func() {
			_ = h.notifier.SendAlert(
				"Protocolo Desactualizado",
				"WhatsApp rechazó la versión actual de whatsmeow. Ejecuta /actualizar en Telegram para actualizar y recompilar wa-worker.",
			)
		}()
	}
}

func (h *Handler) handleUndecryptableMessage(evt *events.UndecryptableMessage) {
	if evt == nil {
		return
	}

	if evt.IsUnavailable && evt.UnavailableType == events.UnavailableTypeViewOnce {
		ts := evt.Info.Timestamp.Unix()
		if ts <= 0 {
			ts = time.Now().Unix()
		}

		ctxMeta, cancelMeta := context.WithTimeout(context.Background(), 8*time.Second)
		nombreContacto, telefono := h.resolveContactAndPhone(ctxMeta, evt.Info.Sender, evt.Info.PushName, evt.Info.IsFromMe)
		nombreChat, esGrupo := h.resolveChatInfo(ctxMeta, evt.Info)
		cancelMeta()

		remitenteLegacy := nombreContacto
		if telefono != "" {
			remitenteLegacy = fmt.Sprintf("%s (+%s)", nombreContacto, telefono)
		}

		rec := db.MessageRecord{
			ID:             evt.Info.ID,
			ChatID:         evt.Info.Chat.String(),
			Remitente:      remitenteLegacy,
			NombreContacto: nombreContacto,
			Telefono:       telefono,
			NombreChat:     nombreChat,
			EsGrupo:        esGrupo,
			EsViewOnce:     1,
			Tipo:           "view_once",
			Contenido:      "WhatsApp no entregó el archivo multimedia a dispositivos vinculados (solo disponible en el teléfono principal).",
			RutaArchivo:    "",
			Timestamp:      ts,
			FechaLocal:     time.Unix(ts, 0).In(time.Local).Format("2006-01-02 15:04:05"),
			Eliminado:      0,
		}

		ctxDB, cancelDB := context.WithTimeout(context.Background(), 10*time.Second)
		if err := h.store.SaveMessage(ctxDB, rec); err != nil {
			log.Printf("[ERR] Error guardando ViewOnce no disponible %s: %v\n", rec.ID, err)
		}
		h.populateMessageTopicMeta(ctxDB, &rec, evt.Info)
		cancelDB()

		log.Printf("[VIEWONCE-BLOCKED] WhatsApp bloqueó payload ViewOnce %s de %s (%s). Avisando por Telegram...\n",
			rec.ID, rec.NombreContacto, rec.Telefono)

		go func(r db.MessageRecord) {
			ctxTG, cancelTG := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancelTG()
			if err := h.notifier.SendViewOnceUnavailable(ctxTG, &r); err != nil {
				log.Printf("[ERR] Falló aviso ViewOnce bloqueado %s: %v\n", r.ID, err)
			}
		}(rec)
		return
	}

	log.Printf("[WA] Mensaje no descifrable (ID=%s, IsUnavailable=%v, Type=%s)\n",
		evt.Info.ID, evt.IsUnavailable, evt.UnavailableType)
}

func (h *Handler) handleMessage(evt *events.Message) {
	if evt == nil || (evt.Message == nil && evt.RawMessage == nil) {
		return
	}

	// 0. Estados de WhatsApp (status@broadcast)
	if evt.Info.Chat == types.StatusBroadcastJID || evt.Info.Chat.String() == "status@broadcast" {
		h.handleStatusMessage(evt)
		return
	}

	// Descubrimiento automático de contactos/chats/miembros para seguimiento de foto de perfil
	if !evt.Info.IsFromMe {
		if evt.Info.IsGroup {
			h.enqueueGroupSenderForProfileCheck(evt.Info.Sender, evt.Info.PushName, evt.Info.Chat)
		} else {
			h.enqueueUserForProfileCheck(evt.Info.Sender, evt.Info.PushName, "chat")
		}
	} else if !evt.Info.IsGroup && !evt.Info.Chat.IsEmpty() {
		h.enqueueUserForProfileCheck(evt.Info.Chat, "", "chat")
	}

	// 1. Mensajes editados (SecretEncryptedMessage, evt.IsEdit=true, Info.Edit="1" o ProtocolMessage_MESSAGE_EDIT)
	if isEdit, targetID, editedMsg := h.detectEditEvent(evt); isEdit {
		h.handleEditedMessage(evt, targetID, editedMsg)
		return
	}

	msg := unwrapMessage(evt.Message)
	if msg == nil {
		return
	}

	// 2. Detección de mensajes eliminados (ProtocolMessage_REVOKE)
	if protoMsg := msg.GetProtocolMessage(); protoMsg != nil {
		if protoMsg.GetType() == waE2E.ProtocolMessage_REVOKE {
			targetID := protoMsg.GetKey().GetID()
			if targetID == "" {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()

			rec, err := h.store.MarkAsDeleted(ctx, targetID)
			if err != nil {
				log.Printf("[ERR] Error marcando mensaje eliminado %s: %v\n", targetID, err)
				_ = h.notifier.SendAlert("Error SQLite en REVOKE", fmt.Sprintf("No se pudo procesar revocación: %v", err))
				return
			}
			if rec != nil {
				h.enrichRecordIfNeeded(ctx, evt.Info, rec)
				h.populateMessageTopicMeta(ctx, rec, evt.Info)
				log.Printf("[REVOKE] Mensaje %s eliminado por %s. Enviando alerta...\n", rec.ID, rec.NombreContacto)
				if err := h.notifier.SendRevokedMessage(ctx, rec); err != nil {
					log.Printf("[ERR] Falló envío de alerta de mensaje eliminado %s: %v\n", rec.ID, err)
				}
			}
			return
		}
		return
	}

	ts := evt.Info.Timestamp.Unix()
	if ts <= 0 {
		ts = time.Now().Unix()
	}

	isViewOnce := isMessageViewOnce(evt, msg)

	tipo, contenido, mediaPath, dlErr := h.extractAndDownload(evt.Info.ID, ts, msg, isViewOnce, h.mediaDir)
	if dlErr != nil {
		log.Printf("[ERR] Error descargando multimedia de %s: %v\n", evt.Info.ID, dlErr)
		_ = h.notifier.SendAlert("Error Descargando Multimedia", fmt.Sprintf("Tipo %s: %v", tipo, dlErr))
	}

	if tipo == "" {
		return
	}

	ctxMeta, cancelMeta := context.WithTimeout(context.Background(), 8*time.Second)
	nombreContacto, telefono := h.resolveContactAndPhone(ctxMeta, evt.Info.Sender, evt.Info.PushName, evt.Info.IsFromMe)
	nombreChat, esGrupo := h.resolveChatInfo(ctxMeta, evt.Info)
	cancelMeta()

	remitenteLegacy := nombreContacto
	if telefono != "" {
		remitenteLegacy = fmt.Sprintf("%s (+%s)", nombreContacto, telefono)
	}

	viewOnceInt := 0
	if isViewOnce {
		viewOnceInt = 1
	}

	rec := db.MessageRecord{
		ID:                evt.Info.ID,
		ChatID:            evt.Info.Chat.String(),
		Remitente:         remitenteLegacy,
		NombreContacto:    nombreContacto,
		Telefono:          telefono,
		NombreChat:        nombreChat,
		EsGrupo:           esGrupo,
		EsViewOnce:        viewOnceInt,
		Tipo:              tipo,
		Contenido:         contenido,
		ContenidoOriginal: contenido,
		Editado:           0,
		RutaArchivo:       mediaPath,
		Timestamp:         ts,
		FechaLocal:        time.Unix(ts, 0).In(time.Local).Format("2006-01-02 15:04:05"),
		Eliminado:         0,
	}

	ctxDB, cancelDB := context.WithTimeout(context.Background(), 10*time.Second)
	if err := h.store.SaveMessage(ctxDB, rec); err != nil {
		log.Printf("[ERR] Error guardando mensaje %s en SQLite: %v\n", rec.ID, err)
		_ = h.notifier.SendAlert("Error Guardando en SQLite", fmt.Sprintf("No se pudo guardar mensaje en historial: %v", err))
	}
	if isViewOnce {
		h.populateMessageTopicMeta(ctxDB, &rec, evt.Info)
	}
	cancelDB()

	if isViewOnce {
		log.Printf("[VIEWONCE] Interceptado mensaje %s de %s (%s). Enviando a Telegram...\n", rec.ID, rec.NombreContacto, rec.Telefono)
		go func(r db.MessageRecord) {
			ctxTG, cancelTG := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancelTG()
			if err := h.notifier.SendViewOnceMessage(ctxTG, &r); err != nil {
				log.Printf("[ERR] Falló envío de ViewOnce %s a Telegram: %v\n", r.ID, err)
			}
		}(rec)
	}
}

func (h *Handler) handleStatusMessage(evt *events.Message) {
	if !evt.Info.IsFromMe {
		h.enqueueUserForProfileCheck(evt.Info.Sender, evt.Info.PushName, "estado")
	}

	msg := unwrapMessage(evt.Message)
	if msg == nil {
		return
	}

	if protoMsg := msg.GetProtocolMessage(); protoMsg != nil {
		if protoMsg.GetType() == waE2E.ProtocolMessage_REVOKE {
			targetID := protoMsg.GetKey().GetID()
			if targetID == "" {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			st, err := h.store.MarkStatusAsDeleted(ctx, targetID)
			if err != nil {
				log.Printf("[ERR] Error marcando estado eliminado %s: %v\n", targetID, err)
				return
			}
			if st != nil {
				if st.NombreContacto == "" || st.Telefono == "" {
					n, p := h.resolveContactAndPhone(ctx, evt.Info.Sender, evt.Info.PushName, evt.Info.IsFromMe)
					if st.NombreContacto == "" {
						st.NombreContacto = n
					}
					if st.Telefono == "" {
						st.Telefono = p
					}
				}
				log.Printf("[STATUS-REVOKE] Estado %s eliminado por %s. Enviando detalle a Telegram...\n", st.ID, st.NombreContacto)
				if err := h.notifier.SendRevokedStatus(ctx, st); err != nil {
					log.Printf("[ERR] Falló aviso de estado eliminado %s: %v\n", st.ID, err)
				}
			}
		}
		return
	}

	ts := evt.Info.Timestamp.Unix()
	if ts <= 0 {
		ts = time.Now().Unix()
	}

	tipo, contenido, mediaPath, dlErr := h.extractAndDownload(evt.Info.ID, ts, msg, false, h.statusDir)
	if dlErr != nil {
		log.Printf("[ERR] Error descargando multimedia de estado %s: %v\n", evt.Info.ID, dlErr)
	}
	if tipo == "" {
		return
	}

	ctxMeta, cancelMeta := context.WithTimeout(context.Background(), 8*time.Second)
	nombreContacto, telefono := h.resolveContactAndPhone(ctxMeta, evt.Info.Sender, evt.Info.PushName, evt.Info.IsFromMe)
	cancelMeta()

	st := db.StatusRecord{
		ID:             evt.Info.ID,
		RemitenteJID:   evt.Info.Sender.String(),
		NombreContacto: nombreContacto,
		Telefono:       telefono,
		Tipo:           tipo,
		Contenido:      contenido,
		RutaArchivo:    mediaPath,
		Timestamp:      ts,
		FechaLocal:     time.Unix(ts, 0).In(time.Local).Format("2006-01-02 15:04:05"),
		Eliminado:      0,
	}

	ctxDB, cancelDB := context.WithTimeout(context.Background(), 15*time.Second)
	inserted, err := h.store.SaveStatus(ctxDB, st)
	cancelDB()
	if err != nil {
		log.Printf("[ERR] Error guardando estado %s en SQLite: %v\n", st.ID, err)
		return
	}

	if inserted {
		log.Printf("[STATUS] Nuevo estado (%s) de %s (%s). Enviando al grupo Estados...\n", st.Tipo, st.NombreContacto, st.Telefono)
		go func(s db.StatusRecord) {
			ctxTG, cancelTG := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancelTG()
			if err := h.notifier.SendWhatsAppStatus(ctxTG, &s); err != nil {
				log.Printf("[ERR] Falló envío de estado %s a Telegram: %v\n", s.ID, err)
			}
		}(st)
	}
}

func extractEditProtocol(msg *waE2E.Message) (targetID string, editedContent *waE2E.Message, ok bool) {
	unwrapped := unwrapMessage(msg)
	if unwrapped == nil {
		return "", nil, false
	}
	if protoMsg := unwrapped.GetProtocolMessage(); protoMsg != nil && protoMsg.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT {
		return protoMsg.GetKey().GetID(), unwrapMessage(protoMsg.GetEditedMessage()), true
	}
	return "", nil, false
}

func (h *Handler) detectEditEvent(evt *events.Message) (isEdit bool, targetID string, editedMsg *waE2E.Message) {
	// 1. Ediciones cifradas modernas (SecretEncryptedMessage, común en Android / multidispositivo)
	var secCarrier *waE2E.Message
	if u := unwrapMessage(evt.Message); u != nil && u.GetSecretEncryptedMessage() != nil {
		secCarrier = u
	} else if u := unwrapMessage(evt.RawMessage); u != nil && u.GetSecretEncryptedMessage() != nil {
		secCarrier = u
	}
	if secCarrier != nil {
		secMsg := secCarrier.GetSecretEncryptedMessage()
		targetKeyID := secMsg.GetTargetMessageKey().GetID()
		isEditFlag := evt.IsEdit ||
			evt.Info.Edit == types.EditAttributeMessageEdit ||
			strings.Contains(strings.ToUpper(secMsg.GetSecretEncType().String()), "EDIT")

		evtForDecrypt := evt
		if evt.Message == nil || evt.Message.GetSecretEncryptedMessage() == nil {
			cp := *evt
			cp.Message = secCarrier
			evtForDecrypt = &cp
		}

		decCtx, decCancel := context.WithTimeout(context.Background(), 10*time.Second)
		decrypted, err := h.client.DecryptSecretEncryptedMessage(decCtx, evtForDecrypt)
		decCancel()
		if err != nil {
			log.Printf("[EDIT-ERR] Error descifrando SecretEncryptedMessage (targetKeyID=%q, infoID=%q, edit=%q, encType=%s): %v\n",
				targetKeyID, evt.Info.ID, evt.Info.Edit, secMsg.GetSecretEncType().String(), err)
			if isEditFlag {
				return true, pickFirstNonEmpty(targetKeyID, evt.Info.ID), nil
			}
		} else if decrypted != nil {
			if id, content, ok := extractEditProtocol(decrypted); ok {
				return true, pickFirstNonEmpty(id, targetKeyID, evt.Info.ID), content
			}
			if isEditFlag {
				return true, pickFirstNonEmpty(targetKeyID, evt.Info.ID), unwrapMessage(decrypted)
			}
		}
	}

	// 2. Ediciones clásicas (ProtocolMessage_MESSAGE_EDIT o wrapper EditedMessage)
	if id, content, ok := extractEditProtocol(evt.Message); ok {
		if id == "" {
			id = evt.Info.ID
		}
		if content == nil {
			_, content, _ = extractEditProtocol(evt.RawMessage)
		}
		return true, id, content
	}

	if id, content, ok := extractEditProtocol(evt.RawMessage); ok {
		if id == "" {
			id = evt.Info.ID
		}
		if content == nil {
			if candidate := unwrapMessage(evt.Message); candidate != nil && candidate.GetProtocolMessage() == nil {
				content = candidate
			}
		}
		return true, id, content
	}

	if evt.IsEdit || evt.Info.Edit == types.EditAttributeMessageEdit {
		content := unwrapMessage(evt.Message)
		if content == nil || content.GetProtocolMessage() != nil {
			if rawUnwrapped := unwrapMessage(evt.RawMessage); rawUnwrapped != nil && rawUnwrapped.GetProtocolMessage() == nil {
				content = rawUnwrapped
			}
		}
		return true, evt.Info.ID, content
	}

	return false, "", nil
}

func (h *Handler) handleEditedMessage(evt *events.Message, targetID string, msg *waE2E.Message) {
	if targetID == "" || msg == nil {
		log.Printf("[EDIT-SKIP] Edición ignorada por falta de targetID (%q) o contenido nil (IsEdit=%v, Info.Edit=%q, Raw=%s, Msg=%s)\n",
			targetID, evt.IsEdit, evt.Info.Edit, protoSummary(evt.RawMessage), protoSummary(evt.Message))
		return
	}

	ts := evt.Info.Timestamp.Unix()
	if ts <= 0 {
		ts = time.Now().Unix()
	}

	tipo, newContent := extractTextOrCaption(msg)
	if tipo == "" {
		log.Printf("[EDIT-SKIP] Edición detectada para %s pero sin tipo de texto/caption compatible (IsEdit=%v, Info.Edit=%q, Unwrapped=%s, Raw=%s)\n",
			targetID, evt.IsEdit, evt.Info.Edit, protoSummary(msg), protoSummary(evt.RawMessage))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, found, err := h.store.RecordMessageEdit(ctx, targetID, newContent, ts)
	if err != nil {
		log.Printf("[ERR] Error registrando edición de %s: %v\n", targetID, err)
		return
	}

	if !found {
		// El mensaje original no existía en la DB (p.ej. anterior al arranque). Guardarlo como base para futuras ediciones.
		nombreContacto, telefono := h.resolveContactAndPhone(ctx, evt.Info.Sender, evt.Info.PushName, evt.Info.IsFromMe)
		nombreChat, esGrupo := h.resolveChatInfo(ctx, evt.Info)
		remitenteLegacy := nombreContacto
		if telefono != "" {
			remitenteLegacy = fmt.Sprintf("%s (+%s)", nombreContacto, telefono)
		}

		rec := db.MessageRecord{
			ID:                targetID,
			ChatID:            evt.Info.Chat.String(),
			Remitente:         remitenteLegacy,
			NombreContacto:    nombreContacto,
			Telefono:          telefono,
			NombreChat:        nombreChat,
			EsGrupo:           esGrupo,
			Tipo:              tipo,
			Contenido:         newContent,
			ContenidoOriginal: newContent,
			Editado:           1,
			Timestamp:         ts,
			FechaLocal:        time.Unix(ts, 0).In(time.Local).Format("2006-01-02 15:04:05"),
		}
		if err := h.store.SaveMessage(ctx, rec); err != nil {
			log.Printf("[ERR] Error guardando mensaje editado base %s: %v\n", targetID, err)
		}

		synthetic := &db.EditResult{
			Record:       rec,
			OriginalText: "(Mensaje original previo al inicio del monitor)",
			PreviousText: "(Mensaje original previo al inicio del monitor)",
			NewText:      newContent,
			EditNumber:   1,
		}
		h.populateMessageTopicMeta(ctx, &synthetic.Record, evt.Info)
		log.Printf("[EDIT] Mensaje %s editado (sin original en DB). Enviando aviso a Telegram...\n", targetID)
		if err := h.notifier.SendEditedMessage(ctx, synthetic); err != nil {
			log.Printf("[ERR] Falló envío de alerta de edición %s: %v\n", targetID, err)
		}
		return
	}

	if res != nil {
		h.enrichRecordIfNeeded(ctx, evt.Info, &res.Record)
		h.populateMessageTopicMeta(ctx, &res.Record, evt.Info)
		log.Printf("[EDIT #%d] Mensaje %s editado por %s. Enviando comparación a Telegram...\n",
			res.EditNumber, res.Record.ID, res.Record.NombreContacto)
		if err := h.notifier.SendEditedMessage(ctx, res); err != nil {
			log.Printf("[ERR] Falló envío de alerta de edición %s: %v\n", res.Record.ID, err)
		}
	} else {
		log.Printf("[EDIT-SKIP] Edición recibida para %s pero el texto no cambió respecto a la versión guardada.\n", targetID)
	}
}

func extractTextOrCaption(msg *waE2E.Message) (tipo, content string) {
	if msg == nil {
		return "", ""
	}
	switch {
	case msg.GetConversation() != "":
		return "texto", msg.GetConversation()
	case msg.GetExtendedTextMessage() != nil && msg.GetExtendedTextMessage().GetText() != "":
		return "texto", msg.GetExtendedTextMessage().GetText()
	case msg.GetImageMessage() != nil:
		return "imagen", msg.GetImageMessage().GetCaption()
	case msg.GetVideoMessage() != nil:
		return "video", msg.GetVideoMessage().GetCaption()
	case msg.GetDocumentMessage() != nil:
		return "documento", msg.GetDocumentMessage().GetCaption()
	case msg.GetEventMessage() != nil:
		ev := msg.GetEventMessage()
		if ev.GetDescription() != "" {
			return "texto", strings.TrimSpace(ev.GetName() + "\n" + ev.GetDescription())
		}
		if ev.GetName() != "" {
			return "texto", ev.GetName()
		}
	case msg.GetPollCreationMessage() != nil && msg.GetPollCreationMessage().GetName() != "":
		return "texto", msg.GetPollCreationMessage().GetName()
	case msg.GetPollCreationMessageV2() != nil && msg.GetPollCreationMessageV2().GetName() != "":
		return "texto", msg.GetPollCreationMessageV2().GetName()
	case msg.GetPollCreationMessageV3() != nil && msg.GetPollCreationMessageV3().GetName() != "":
		return "texto", msg.GetPollCreationMessageV3().GetName()
	}
	return "", ""
}

func protoSummary(msg *waE2E.Message) string {
	if msg == nil {
		return "<nil>"
	}
	s := strings.TrimSpace(msg.String())
	if len(s) > 400 {
		return s[:400] + "..."
	}
	if s == "" {
		return "<empty>"
	}
	return s
}

func isMessageViewOnce(evt *events.Message, unwrapped *waE2E.Message) bool {
	if evt.IsViewOnce || evt.IsViewOnceV2 || evt.IsViewOnceV2Extension {
		return true
	}
	if evt.Message != nil {
		if evt.Message.GetViewOnceMessage() != nil ||
			evt.Message.GetViewOnceMessageV2() != nil ||
			evt.Message.GetViewOnceMessageV2Extension() != nil {
			return true
		}
	}
	if unwrapped != nil {
		if unwrapped.GetImageMessage().GetViewOnce() ||
			unwrapped.GetVideoMessage().GetViewOnce() ||
			unwrapped.GetAudioMessage().GetViewOnce() {
			return true
		}
	}
	return false
}

func (h *Handler) resolveContactAndPhone(ctx context.Context, jid types.JID, pushName string, isFromMe bool) (name, phone string) {
	resolvedJID := jid

	if resolvedJID.Server == types.HiddenUserServer && h.client.Store != nil && h.client.Store.LIDs != nil {
		if pnJID, err := h.client.Store.LIDs.GetPNForLID(ctx, resolvedJID); err == nil && !pnJID.IsEmpty() {
			resolvedJID = pnJID
		}
	}

	if resolvedJID.Server == types.DefaultUserServer || resolvedJID.Server == types.LegacyUserServer {
		phone = resolvedJID.User
	}

	var contactName string
	if h.client.Store != nil && h.client.Store.Contacts != nil {
		if c, err := h.client.Store.Contacts.GetContact(ctx, resolvedJID); err == nil && c.Found {
			contactName = pickFirstNonEmpty(c.FullName, c.FirstName, c.BusinessName, c.PushName)
		}
		if contactName == "" && resolvedJID != jid {
			if c, err := h.client.Store.Contacts.GetContact(ctx, jid); err == nil && c.Found {
				contactName = pickFirstNonEmpty(c.FullName, c.FirstName, c.BusinessName, c.PushName)
			}
		}
	}

	name = pickFirstNonEmpty(contactName, strings.TrimSpace(pushName))
	if isFromMe {
		if name != "" {
			name = name + " (Tú)"
		} else {
			name = "Tú"
		}
	}
	if name == "" {
		if phone != "" {
			name = "+" + phone
		} else {
			name = "Contacto desconocido"
		}
	}

	return name, phone
}

func (h *Handler) resolveChatInfo(ctx context.Context, info types.MessageInfo) (chatName string, isGroup int) {
	if info.IsGroup || info.Chat.Server == types.GroupServer {
		return h.getGroupName(ctx, info.Chat), 1
	}

	if info.IsFromMe && !info.Chat.IsEmpty() {
		destName, destPhone := h.resolveContactAndPhone(ctx, info.Chat, "", false)
		if destPhone != "" && !strings.Contains(destName, destPhone) {
			return fmt.Sprintf("Privado con %s (+%s)", destName, destPhone), 0
		}
		return fmt.Sprintf("Privado con %s", destName), 0
	}

	return "Privado", 0
}

func (h *Handler) getGroupName(ctx context.Context, groupJID types.JID) string {
	key := groupJID.String()

	h.mu.Lock()
	if cached, ok := h.groupCache[key]; ok && time.Now().Before(cached.expiresAt) {
		h.mu.Unlock()
		return cached.name
	}
	h.mu.Unlock()

	if info, err := h.client.GetGroupInfo(ctx, groupJID); err == nil && info != nil && strings.TrimSpace(info.GroupName.Name) != "" {
		name := strings.TrimSpace(info.GroupName.Name)
		h.setCachedGroupName(key, name)
		return name
	}

	return "Grupo de WhatsApp"
}

func (h *Handler) setCachedGroupName(key, name string) {
	name = strings.TrimSpace(name)
	if key == "" || name == "" {
		return
	}
	h.mu.Lock()
	h.groupCache[key] = cachedGroup{
		name:      name,
		expiresAt: time.Now().Add(30 * time.Minute),
	}
	h.mu.Unlock()
}

func (h *Handler) enrichRecordIfNeeded(ctx context.Context, info types.MessageInfo, rec *db.MessageRecord) {
	if rec.NombreContacto == "" {
		rec.NombreContacto, rec.Telefono = h.resolveContactAndPhone(ctx, info.Sender, info.PushName, info.IsFromMe)
	}
	if rec.NombreChat == "" {
		rec.NombreChat, rec.EsGrupo = h.resolveChatInfo(ctx, info)
	}
}

func (h *Handler) populateMessageTopicMeta(ctx context.Context, rec *db.MessageRecord, info types.MessageInfo) {
	if rec == nil {
		return
	}

	if rec.EsGrupo == 1 || strings.HasSuffix(rec.ChatID, "@g.us") {
		groupJIDStr := strings.TrimSpace(rec.ChatID)
		if groupJIDStr == "" && !info.Chat.IsEmpty() {
			groupJIDStr = info.Chat.String()
		}
		groupName := strings.TrimSpace(rec.NombreChat)
		if !info.Chat.IsEmpty() && info.Chat.Server == types.GroupServer {
			if live := h.getGroupName(ctx, info.Chat); live != "" && live != "Grupo de WhatsApp" {
				groupName = live
			}
		} else if parsed, err := types.ParseJID(groupJIDStr); err == nil && parsed.Server == types.GroupServer {
			if live := h.getGroupName(ctx, parsed); live != "" && live != "Grupo de WhatsApp" {
				groupName = live
			}
		}
		if (groupName == "" || groupName == "Grupo de WhatsApp") && groupJIDStr != "" {
			if dbName, _ := h.store.GetGroupName(ctx, groupJIDStr); dbName != "" {
				groupName = dbName
			}
		}
		if groupName != "" {
			rec.NombreChat = groupName
		}

		if rec.Telefono != "" && rec.NombreContacto != "Tú" && !strings.HasSuffix(rec.NombreContacto, " (Tú)") {
			if tc, _ := h.store.GetTrackedContact(ctx, "pn:"+strings.TrimPrefix(rec.Telefono, "+")); tc != nil && tc.Nombre != "" {
				if tc.EsContacto == 1 || rec.NombreContacto == "" || strings.HasPrefix(rec.NombreContacto, "+") || rec.NombreContacto == "Contacto desconocido" {
					rec.NombreContacto = tc.Nombre
				}
			}
		}

		if groupJIDStr != "" {
			rec.TopicKey = "grp:" + groupJIDStr
			rec.TopicTitle = telegram.BuildGroupTopicTitle(groupName)
		}
		return
	}

	peerJID := info.Chat
	if peerJID.IsEmpty() && rec.ChatID != "" {
		if parsed, err := types.ParseJID(rec.ChatID); err == nil {
			peerJID = parsed
		}
	}
	if peerJID.IsEmpty() {
		return
	}

	normPeer := h.normalizeUserJID(ctx, peerJID)
	isSaved, savedName := h.isSavedAddressBookContact(ctx, normPeer, peerJID)
	peerName, peerPhone := h.resolveContactAndPhone(ctx, normPeer, savedName, false)
	if normPeer != peerJID && (peerName == "" || peerName == "Contacto desconocido" || strings.HasPrefix(peerName, "+")) {
		altName, _ := h.resolveContactAndPhone(ctx, peerJID, savedName, false)
		if altName != "" && altName != "Contacto desconocido" {
			peerName = altName
		}
	}
	if isSaved && savedName != "" {
		peerName = savedName
	}

	contactKey := buildProfileContactKey(peerPhone, normPeer.String())
	tc, _ := h.store.GetTrackedContact(ctx, contactKey)
	if tc == nil && peerJID != normPeer {
		altKey := buildProfileContactKey("", peerJID.String())
		if altTC, _ := h.store.GetTrackedContact(ctx, altKey); altTC != nil {
			tc = altTC
			contactKey = altKey
		}
	}
	if tc != nil {
		if tc.Nombre != "" && (tc.EsContacto == 1 || peerName == "" || peerName == "Contacto desconocido" || strings.HasPrefix(peerName, "+")) {
			peerName = tc.Nombre
		}
		if peerPhone == "" && tc.Telefono != "" {
			peerPhone = tc.Telefono
		}
	}

	isSelfMsg := info.IsFromMe || rec.NombreContacto == "Tú" || strings.HasSuffix(rec.NombreContacto, " (Tú)")
	if peerPhone == "" && !isSelfMsg && rec.Telefono != "" {
		peerPhone = rec.Telefono
		contactKey = buildProfileContactKey(peerPhone, normPeer.String())
	}

	if !isSelfMsg {
		if peerName != "" && peerName != "Contacto desconocido" {
			rec.NombreContacto = peerName
		}
		if peerPhone != "" {
			rec.Telefono = peerPhone
		}
	} else if peerName != "" {
		if peerPhone != "" && !strings.Contains(peerName, peerPhone) {
			rec.NombreChat = fmt.Sprintf("Privado con %s (+%s)", peerName, peerPhone)
		} else {
			rec.NombreChat = fmt.Sprintf("Privado con %s", peerName)
		}
	}

	rec.TopicKey = contactKey
	rec.TopicTitle = telegram.BuildMessageContactTopicTitle(peerName, peerPhone)
}

func pickFirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (h *Handler) extractAndDownload(msgID string, ts int64, msg *waE2E.Message, isViewOnce bool, targetDir string) (tipo, contenido, rutaArchivo string, err error) {
	prefix := ""
	if isViewOnce {
		prefix = "[Ver una sola vez] "
	}

	switch {
	case msg.GetImageMessage() != nil:
		im := msg.GetImageMessage()
		tipo = "imagen"
		contenido = prefix + im.GetCaption()
		rutaArchivo, err = h.downloadMedia(msgID, ts, im, im.GetMimetype(), ".jpg", targetDir)
		return

	case msg.GetVideoMessage() != nil:
		vm := msg.GetVideoMessage()
		tipo = "video"
		contenido = prefix + vm.GetCaption()
		rutaArchivo, err = h.downloadMedia(msgID, ts, vm, vm.GetMimetype(), ".mp4", targetDir)
		return

	case msg.GetAudioMessage() != nil:
		am := msg.GetAudioMessage()
		tipo = "audio"
		if am.GetPTT() {
			contenido = prefix + "[Nota de voz]"
		} else {
			contenido = prefix + "[Audio]"
		}
		rutaArchivo, err = h.downloadMedia(msgID, ts, am, am.GetMimetype(), ".ogg", targetDir)
		return

	case msg.GetStickerMessage() != nil:
		sm := msg.GetStickerMessage()
		tipo = "sticker"
		contenido = prefix + "[Sticker]"
		rutaArchivo, err = h.downloadMedia(msgID, ts, sm, sm.GetMimetype(), ".webp", targetDir)
		return

	case msg.GetDocumentMessage() != nil:
		dm := msg.GetDocumentMessage()
		tipo = "documento"
		fileName := strings.TrimSpace(dm.GetFileName())
		caption := strings.TrimSpace(dm.GetCaption())
		switch {
		case fileName != "" && caption != "":
			contenido = prefix + fileName + " - " + caption
		case fileName != "":
			contenido = prefix + fileName
		default:
			contenido = prefix + caption
		}
		fallbackExt := filepath.Ext(fileName)
		if fallbackExt == "" {
			fallbackExt = ".bin"
		}
		rutaArchivo, err = h.downloadMedia(msgID, ts, dm, dm.GetMimetype(), fallbackExt, targetDir)
		return

	case msg.GetConversation() != "":
		tipo = "texto"
		contenido = prefix + msg.GetConversation()
		return

	case msg.GetExtendedTextMessage() != nil && msg.GetExtendedTextMessage().GetText() != "":
		tipo = "texto"
		contenido = prefix + msg.GetExtendedTextMessage().GetText()
		return
	}

	return "", "", "", nil
}

func (h *Handler) downloadMedia(msgID string, ts int64, downloadable whatsmeow.DownloadableMessage, mimeType, fallbackExt, targetDir string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	data, err := h.client.Download(ctx, downloadable)
	if err != nil {
		return "", err
	}

	ext := resolveExtension(mimeType, fallbackExt)
	safeID := sanitizeID(msgID)
	filename := fmt.Sprintf("%d_%s%s", ts, safeID, ext)
	fullPath := filepath.Join(targetDir, filename)

	if err := os.WriteFile(fullPath, data, 0o640); err != nil {
		return "", fmt.Errorf("error escribiendo archivo %s: %w", fullPath, err)
	}

	return fullPath, nil
}

func unwrapMessage(msg *waE2E.Message) *waE2E.Message {
	current := msg
	for i := 0; i < 12 && current != nil; i++ {
		switch {
		case current.GetDeviceSentMessage() != nil && current.GetDeviceSentMessage().GetMessage() != nil:
			current = current.GetDeviceSentMessage().GetMessage()
		case current.GetBotInvokeMessage() != nil && current.GetBotInvokeMessage().GetMessage() != nil:
			current = current.GetBotInvokeMessage().GetMessage()
		case current.GetViewOnceMessage() != nil && current.GetViewOnceMessage().GetMessage() != nil:
			current = current.GetViewOnceMessage().GetMessage()
		case current.GetViewOnceMessageV2() != nil && current.GetViewOnceMessageV2().GetMessage() != nil:
			current = current.GetViewOnceMessageV2().GetMessage()
		case current.GetViewOnceMessageV2Extension() != nil && current.GetViewOnceMessageV2Extension().GetMessage() != nil:
			current = current.GetViewOnceMessageV2Extension().GetMessage()
		case current.GetEphemeralMessage() != nil && current.GetEphemeralMessage().GetMessage() != nil:
			current = current.GetEphemeralMessage().GetMessage()
		case current.GetDocumentWithCaptionMessage() != nil && current.GetDocumentWithCaptionMessage().GetMessage() != nil:
			current = current.GetDocumentWithCaptionMessage().GetMessage()
		case current.GetEditedMessage() != nil && current.GetEditedMessage().GetMessage() != nil:
			current = current.GetEditedMessage().GetMessage()
		case current.GetGroupStatusMessage() != nil && current.GetGroupStatusMessage().GetMessage() != nil:
			current = current.GetGroupStatusMessage().GetMessage()
		case current.GetGroupStatusMessageV2() != nil && current.GetGroupStatusMessageV2().GetMessage() != nil:
			current = current.GetGroupStatusMessageV2().GetMessage()
		case current.GetLottieStickerMessage() != nil && current.GetLottieStickerMessage().GetMessage() != nil:
			current = current.GetLottieStickerMessage().GetMessage()
		case current.GetAssociatedChildMessage() != nil && current.GetAssociatedChildMessage().GetMessage() != nil:
			current = current.GetAssociatedChildMessage().GetMessage()
		default:
			return current
		}
	}
	return current
}

func resolveExtension(mimeType, fallback string) string {
	cleanMime := strings.TrimSpace(strings.Split(mimeType, ";")[0])
	switch strings.ToLower(cleanMime) {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "video/mp4":
		return ".mp4"
	case "audio/ogg", "audio/opus":
		return ".ogg"
	case "audio/mpeg":
		return ".mp3"
	case "audio/mp4":
		return ".m4a"
	case "application/pdf":
		return ".pdf"
	}

	if cleanMime != "" {
		exts, err := mime.ExtensionsByType(cleanMime)
		if err == nil && len(exts) > 0 {
			return exts[0]
		}
	}

	if !strings.HasPrefix(fallback, ".") {
		return "." + fallback
	}
	return fallback
}

func sanitizeID(id string) string {
	var b strings.Builder
	b.Grow(len(id))
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return fmt.Sprintf("msg_%d", time.Now().UnixNano())
	}
	return b.String()
}
