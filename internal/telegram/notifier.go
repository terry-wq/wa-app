package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"wa-monitor-termux/internal/db"
)

const (
	maxTelegramTextLen    = 4000
	maxTelegramCaptionLen = 1000
)

type Notifier struct {
	bot             *tgbotapi.BotAPI
	token           string
	adminChatID     int64
	statusGroupID   int64
	profileGroupID  int64
	messagesGroupID int64
	store           *db.Store
	httpClient      *http.Client
	topicMu         sync.Mutex
	forumHintSent   map[int64]bool
}

type tgAPIResponse struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	Result      json.RawMessage `json:"result"`
	Parameters  *struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters,omitempty"`
}

type tgForumTopic struct {
	MessageThreadID int    `json:"message_thread_id"`
	Name            string `json:"name"`
}

type tgSentMessage struct {
	MessageID int `json:"message_id"`
}

func NewNotifier(token string, adminChatID, statusGroupID, profileGroupID, messagesGroupID int64, store *db.Store) (*Notifier, error) {
	bot, err := tgbotapi.NewBotAPI(token)
	if err != nil {
		return nil, fmt.Errorf("error inicializando bot de Telegram: %w", err)
	}
	return &Notifier{
		bot:             bot,
		token:           token,
		adminChatID:     adminChatID,
		statusGroupID:   statusGroupID,
		profileGroupID:  profileGroupID,
		messagesGroupID: messagesGroupID,
		store:           store,
		httpClient:      &http.Client{Timeout: 90 * time.Second},
		forumHintSent:   make(map[int64]bool),
	}, nil
}

func (n *Notifier) SetStore(store *db.Store) {
	n.topicMu.Lock()
	defer n.topicMu.Unlock()
	n.store = store
}

func (n *Notifier) SendHTML(text string) error {
	chunks := splitText(text, maxTelegramTextLen)
	for _, chunk := range chunks {
		msg := tgbotapi.NewMessage(n.adminChatID, chunk)
		msg.ParseMode = tgbotapi.ModeHTML
		msg.DisableWebPagePreview = true
		if _, err := n.bot.Send(msg); err != nil {
			plain := tgbotapi.NewMessage(n.adminChatID, chunk)
			plain.DisableWebPagePreview = true
			if _, err2 := n.bot.Send(plain); err2 != nil {
				return fmt.Errorf("error enviando mensaje Telegram: %w", err2)
			}
		}
	}
	return nil
}

func (n *Notifier) SendAlert(title, details string) error {
	body := fmt.Sprintf(
		"⚠️ <b>%s</b>\n"+
			"────────────────────\n"+
			"%s\n\n"+
			"🕒 <i>%s</i>",
		html.EscapeString(title),
		html.EscapeString(details),
		time.Now().In(time.Local).Format("02/01/2006 15:04:05"),
	)
	return n.SendHTML(body)
}

func (n *Notifier) SendRevokedMessage(ctx context.Context, rec *db.MessageRecord) error {
	if rec == nil {
		return nil
	}
	header := "🗑️ <b>MENSAJE ELIMINADO</b>"
	if rec.EsViewOnce == 1 {
		header = "🗑️ <b>MENSAJE \"VER UNA SOLA VEZ\" ELIMINADO</b>"
	}
	return n.sendInterceptedCard(ctx, header, "Enviado", rec)
}

func (n *Notifier) SendViewOnceMessage(ctx context.Context, rec *db.MessageRecord) error {
	if rec == nil {
		return nil
	}
	return n.sendInterceptedCard(ctx, "👁️‍🗨️ <b>VER UNA SOLA VEZ INTERCEPTADO</b>", "Recibido", rec)
}

func (n *Notifier) SendViewOnceUnavailable(ctx context.Context, rec *db.MessageRecord) error {
	if rec == nil {
		return nil
	}
	return n.sendInterceptedCard(ctx, "👁️‍🗨️ <b>VER UNA SOLA VEZ RECIBIDO (BLOQUEADO POR WHATSAPP)</b>", "Recibido", rec)
}

func (n *Notifier) SendEditedMessage(ctx context.Context, res *db.EditResult) error {
	if res == nil {
		return nil
	}

	rec := &res.Record
	var b strings.Builder
	b.WriteString(fmt.Sprintf("✏️ <b>MENSAJE EDITADO (Edición #%d)</b>\n", res.EditNumber))
	b.WriteString("────────────────────\n")

	contacto, telefono := resolveDisplayContact(rec)
	if contacto != "" {
		b.WriteString(fmt.Sprintf("👤 <b>Contacto:</b> %s\n", html.EscapeString(contacto)))
	}
	if telefono != "" {
		b.WriteString(fmt.Sprintf("📞 <b>Teléfono:</b> %s\n", html.EscapeString(telefono)))
	}

	if rec.EsGrupo == 1 || strings.HasSuffix(rec.ChatID, "@g.us") {
		grupo := strings.TrimSpace(rec.NombreChat)
		if grupo == "" {
			grupo = "Grupo de WhatsApp"
		}
		b.WriteString(fmt.Sprintf("👥 <b>Grupo:</b> %s\n", html.EscapeString(grupo)))
	} else {
		chatLabel := strings.TrimSpace(rec.NombreChat)
		if chatLabel != "" && chatLabel != contacto {
			b.WriteString(fmt.Sprintf("💬 <b>Chat:</b> %s\n", html.EscapeString(chatLabel)))
		} else {
			b.WriteString("💬 <b>Chat:</b> Privado\n")
		}
	}

	b.WriteString(fmt.Sprintf("🕒 <b>Original:</b> %s\n", formatHumanTime(rec.Timestamp)))
	b.WriteString(fmt.Sprintf("🕒 <b>Editado:</b> %s\n", formatHumanTime(time.Now().Unix())))

	if res.EditNumber > 1 && res.OriginalText != res.PreviousText {
		b.WriteString("\n📌 <b>Texto original:</b>\n<blockquote>")
		b.WriteString(html.EscapeString(res.OriginalText))
		b.WriteString("</blockquote>\n")
	}

	b.WriteString("\n🕘 <b>Texto anterior:</b>\n<blockquote>")
	b.WriteString(html.EscapeString(nonEmpty(res.PreviousText, "(Vacío)")))
	b.WriteString("</blockquote>\n")

	b.WriteString("\n✅ <b>Texto nuevo:</b>\n<blockquote>")
	b.WriteString(html.EscapeString(nonEmpty(res.NewText, "(Vacío)")))
	b.WriteString("</blockquote>")

	if len(res.History) > 2 {
		b.WriteString("\n\n📜 <b>Historial completo de cambios:</b>\n")
		for _, h := range res.History {
			b.WriteString(fmt.Sprintf("• <b>v%d</b> (%s): %s\n",
				h.VersionNum,
				formatHumanTime(h.Timestamp),
				html.EscapeString(truncateRunes(h.TextoNuevo, 180)),
			))
		}
	}

	summary := b.String()
	if n.messagesGroupID != 0 {
		topicKey, topicTitle := resolveMessageTopicRouting(rec)
		if topicKey != "" {
			topicID, err := n.ensureTopicWithTitle(ctx, n.messagesGroupID, "Mensajes", topicKey, topicTitle)
			if err == nil && topicID > 0 {
				_, sendErr := n.sendMessageToChat(ctx, n.messagesGroupID, topicID, 0, summary)
				if sendErr != nil && isThreadNotFoundErr(sendErr) && n.store != nil {
					_ = n.store.DeleteTopicID(ctx, topicKey, n.messagesGroupID)
					if newTopicID, errTopic := n.ensureTopicWithTitle(ctx, n.messagesGroupID, "Mensajes", topicKey, topicTitle); errTopic == nil && newTopicID > 0 {
						_, sendErr = n.sendMessageToChat(ctx, n.messagesGroupID, newTopicID, 0, summary)
					}
				}
				return sendErr
			}
			if err != nil {
				log.Printf("[WARN] No se pudo obtener/crear tema en grupo Mensajes para %s: %v\n", topicTitle, err)
			}
		}
	}

	return n.SendHTML(summary)
}

func (n *Notifier) SendWhatsAppStatus(ctx context.Context, st *db.StatusRecord) error {
	if st == nil {
		return nil
	}
	if n.statusGroupID == 0 {
		log.Printf("[STATUS] Estado %s guardado en SQLite/disco, pero STATUS_GROUP_ID no está configurado en .env.\n", st.ID)
		return nil
	}

	topicID, err := n.ensureContactTopic(ctx, st)
	if err != nil {
		log.Printf("[WARN] No se pudo obtener/crear tema para %s en grupo Estados: %v\n", st.NombreContacto, err)
	}

	var b strings.Builder
	b.WriteString("📸 <b>NUEVO ESTADO DE WHATSAPP</b>\n")
	b.WriteString("────────────────────\n")
	if st.NombreContacto != "" {
		b.WriteString(fmt.Sprintf("👤 <b>Contacto:</b> %s\n", html.EscapeString(st.NombreContacto)))
	}
	if st.Telefono != "" {
		tel := st.Telefono
		if !strings.HasPrefix(tel, "+") {
			tel = "+" + tel
		}
		b.WriteString(fmt.Sprintf("📞 <b>Teléfono:</b> %s\n", html.EscapeString(tel)))
	}
	b.WriteString(fmt.Sprintf("🕒 <b>Publicado:</b> %s\n", formatHumanTime(st.Timestamp)))
	b.WriteString(fmt.Sprintf("📎 <b>Tipo:</b> %s", html.EscapeString(formatTipoLabel(st.Tipo, false))))

	texto := cleanDisplayContent(st.Contenido, st.Tipo)
	if texto != "" {
		b.WriteString("\n\n💬 <b>Contenido:</b>\n<blockquote>")
		b.WriteString(html.EscapeString(texto))
		b.WriteString("</blockquote>")
	}

	summary := b.String()
	sentMsgID, sendErr := n.sendStatusPayload(ctx, topicID, 0, st, summary)
	if sendErr != nil && topicID > 0 && isThreadNotFoundErr(sendErr) {
		// El usuario pudo haber borrado el tema manualmente en Telegram; recrear y reintentar.
		contactKey := buildTopicContactKey(st.Telefono, st.RemitenteJID)
		if n.store != nil {
			_ = n.store.DeleteTopicID(ctx, contactKey, n.statusGroupID)
		}
		if newTopicID, errTopic := n.ensureContactTopic(ctx, st); errTopic == nil && newTopicID > 0 {
			topicID = newTopicID
			sentMsgID, sendErr = n.sendStatusPayload(ctx, newTopicID, 0, st, summary)
		}
	}
	if sendErr == nil && sentMsgID > 0 && n.store != nil {
		_ = n.store.UpdateStatusTelegramMsg(ctx, st.ID, topicID, sentMsgID)
	}
	return sendErr
}

func (n *Notifier) SendRevokedStatus(ctx context.Context, st *db.StatusRecord) error {
	if st == nil || n.statusGroupID == 0 {
		return nil
	}

	topicID, _ := n.ensureContactTopic(ctx, st)

	var b strings.Builder
	b.WriteString("🗑️ <b>ESTADO ELIMINADO ANTES DE LAS 24H</b>\n")
	b.WriteString("────────────────────\n")
	if st.NombreContacto != "" {
		b.WriteString(fmt.Sprintf("👤 <b>Contacto:</b> %s\n", html.EscapeString(st.NombreContacto)))
	} else if st.Telefono == "" {
		b.WriteString("👤 <b>Contacto:</b> Contacto\n")
	}
	if st.Telefono != "" {
		tel := st.Telefono
		if !strings.HasPrefix(tel, "+") {
			tel = "+" + tel
		}
		b.WriteString(fmt.Sprintf("📞 <b>Teléfono:</b> %s\n", html.EscapeString(tel)))
	}
	b.WriteString(fmt.Sprintf("🕒 <b>Publicado originalmente:</b> %s\n", formatHumanTime(st.Timestamp)))
	b.WriteString(fmt.Sprintf("🕒 <b>Eliminado:</b> %s\n", formatHumanTime(time.Now().Unix())))
	b.WriteString(fmt.Sprintf("📎 <b>Tipo:</b> %s", html.EscapeString(formatTipoLabel(st.Tipo, false))))

	if texto := cleanDisplayContent(st.Contenido, st.Tipo); texto != "" {
		b.WriteString("\n\n💬 <b>Contenido del estado eliminado:</b>\n<blockquote>")
		b.WriteString(html.EscapeString(texto))
		b.WriteString("</blockquote>")
	}

	summary := b.String()
	replyTo := 0
	if st.TelegramMsgID > 0 && (st.TelegramTopicID == 0 || st.TelegramTopicID == topicID) {
		replyTo = st.TelegramMsgID
	}

	_, err := n.sendStatusPayload(ctx, topicID, replyTo, st, summary)
	if err != nil && replyTo > 0 && isReplyTargetMissingErr(err) {
		_, err = n.sendStatusPayload(ctx, topicID, 0, st, summary)
	}
	if err != nil && topicID > 0 && isThreadNotFoundErr(err) {
		contactKey := buildTopicContactKey(st.Telefono, st.RemitenteJID)
		if n.store != nil {
			_ = n.store.DeleteTopicID(ctx, contactKey, n.statusGroupID)
		}
		if newTopicID, errTopic := n.ensureContactTopic(ctx, st); errTopic == nil && newTopicID > 0 {
			_, err = n.sendStatusPayload(ctx, newTopicID, 0, st, summary)
		}
	}
	return err
}

func (n *Notifier) sendStatusPayload(ctx context.Context, topicID, replyToMsgID int, st *db.StatusRecord, summary string) (int, error) {
	if st.RutaArchivo == "" {
		return n.sendMessageToChat(ctx, n.statusGroupID, topicID, replyToMsgID, summary)
	}

	stat, err := os.Stat(st.RutaArchivo)
	if err != nil || stat.Size() == 0 {
		return n.sendMessageToChat(ctx, n.statusGroupID, topicID, replyToMsgID, summary+"\n\n⚠️ <i>Archivo multimedia no disponible en disco.</i>")
	}

	const maxBotFileSize = 49 * 1024 * 1024
	if stat.Size() > maxBotFileSize {
		return n.sendMessageToChat(ctx, n.statusGroupID, topicID, replyToMsgID, summary+fmt.Sprintf(
			"\n\n📦 <b>Archivo local (%s):</b>\n<code>%s</code>\n⚠️ <i>Supera el límite de 50 MB de Telegram.</i>",
			FormatBytes(stat.Size()),
			html.EscapeString(filepath.Base(st.RutaArchivo)),
		))
	}

	caption := summary
	if len([]rune(summary)) > maxTelegramCaptionLen {
		if _, err := n.sendMessageToChat(ctx, n.statusGroupID, topicID, replyToMsgID, summary); err != nil {
			return 0, err
		}
		caption = fmt.Sprintf("📸 Estado de %s (%s)",
			html.EscapeString(nonEmpty(st.NombreContacto, st.Telefono, "Contacto")),
			formatHumanTime(st.Timestamp),
		)
	}

	return n.sendMediaToChat(ctx, n.statusGroupID, topicID, replyToMsgID, st.Tipo, st.RutaArchivo, caption)
}

func (n *Notifier) HasProfileGroup() bool {
	return n.profileGroupID != 0
}

func (n *Notifier) HasStatusGroup() bool {
	return n.statusGroupID != 0
}

func (n *Notifier) HasMessagesGroup() bool {
	return n.messagesGroupID != 0
}

func (n *Notifier) SendProfilePictureEvent(ctx context.Context, rec *db.ProfilePicRecord) error {
	if rec == nil {
		return nil
	}
	if n.profileGroupID == 0 {
		log.Printf("[PROFILE] Evento %q para %s (%s) guardado en SQLite/disco, pero PROFILE_GROUP_ID no está configurado en .env.\n",
			rec.Evento, rec.NombreContacto, rec.Telefono)
		return nil
	}

	contactKey := nonEmpty(rec.ContactoKey, buildTopicContactKey(rec.Telefono, rec.JID))
	topicTitle := BuildProfileTopicTitle(rec.NombreContacto, rec.Telefono, rec.Origen, rec.EsContacto, rec.Grupos)
	topicID, err := n.ensureTopicWithTitle(ctx, n.profileGroupID, "Fotos de Perfil", contactKey, topicTitle)
	if err != nil {
		log.Printf("[WARN] No se pudo obtener/crear tema de perfil para %s: %v\n", topicTitle, err)
	}

	isGroupProfile := strings.EqualFold(strings.TrimSpace(rec.Origen), "grupo_perfil") || strings.HasPrefix(contactKey, "grp:")

	var b strings.Builder
	if isGroupProfile {
		switch rec.Evento {
		case "inicial":
			b.WriteString("🖼️ <b>FOTO DE PERFIL DEL GRUPO</b>\n")
		case "cambio":
			b.WriteString("🔄 <b>CAMBIO DE FOTO DE PERFIL DEL GRUPO</b>\n")
		case "eliminada":
			b.WriteString("🚫 <b>FOTO DE PERFIL DEL GRUPO ELIMINADA</b>\n")
		default:
			b.WriteString("🖼️ <b>ACTUALIZACIÓN DE FOTO DEL GRUPO</b>\n")
		}
		b.WriteString("────────────────────\n")

		groupName := strings.TrimSpace(rec.NombreContacto)
		if groupName == "" {
			groupName = "Grupo de WhatsApp"
		}
		b.WriteString(fmt.Sprintf("👥 <b>Grupo:</b> %s\n", html.EscapeString(groupName)))

		if actorLabel := formatActorDisplay(rec.ActorName, rec.ActorPhone); actorLabel != "" {
			if rec.Evento == "eliminada" {
				b.WriteString(fmt.Sprintf("👮 <b>Eliminada por:</b> %s\n", html.EscapeString(actorLabel)))
			} else {
				b.WriteString(fmt.Sprintf("👮 <b>Cambiada por:</b> %s\n", html.EscapeString(actorLabel)))
			}
		}

		b.WriteString("🏷️ <b>Origen:</b> Foto de perfil de grupo\n")
		b.WriteString(fmt.Sprintf("🕒 <b>Fecha:</b> %s", formatHumanTime(rec.Timestamp)))
		if rec.Evento == "eliminada" && rec.PreviousRutaArchivo != "" {
			b.WriteString("\n\n📌 <i>Se adjunta la última foto de perfil del grupo que estaba guardada.</i>")
		}
	} else {
		switch rec.Evento {
		case "inicial":
			b.WriteString("🖼️ <b>FOTO DE PERFIL ACTUAL</b>\n")
		case "cambio":
			b.WriteString("🔄 <b>CAMBIO DE FOTO DE PERFIL</b>\n")
		case "eliminada":
			b.WriteString("🚫 <b>FOTO DE PERFIL ELIMINADA</b>\n")
		default:
			b.WriteString("🖼️ <b>ACTUALIZACIÓN DE FOTO DE PERFIL</b>\n")
		}
		b.WriteString("────────────────────\n")

		personLabel := "👤 <b>Usuario:</b>"
		if rec.EsContacto == 1 {
			personLabel = "👤 <b>Contacto:</b>"
		} else if strings.TrimSpace(rec.Grupos) != "" {
			personLabel = "👤 <b>Integrante:</b>"
		}

		displayName := cleanProfilePersonName(rec.NombreContacto, rec.Telefono)
		if displayName != "" {
			b.WriteString(fmt.Sprintf("%s %s\n", personLabel, html.EscapeString(displayName)))
		} else {
			b.WriteString(fmt.Sprintf("%s <i>Sin nombre público</i>\n", personLabel))
		}

		if rec.Telefono != "" {
			tel := rec.Telefono
			if !strings.HasPrefix(tel, "+") {
				tel = "+" + tel
			}
			b.WriteString(fmt.Sprintf("📞 <b>Teléfono:</b> %s\n", html.EscapeString(tel)))
		}

		origenLabel := formatProfileOriginLabel(rec.Origen, rec.EsContacto, rec.Grupos)
		if origenLabel != "" {
			b.WriteString(fmt.Sprintf("🏷️ <b>Origen:</b> %s\n", html.EscapeString(origenLabel)))
		}

		if grupos := strings.TrimSpace(rec.Grupos); grupos != "" {
			grpLabel := "👥 <b>Grupo:</b>"
			if strings.Contains(grupos, ",") {
				grpLabel = "👥 <b>Grupos:</b>"
			}
			b.WriteString(fmt.Sprintf("%s %s\n", grpLabel, html.EscapeString(grupos)))
		}

		b.WriteString(fmt.Sprintf("🕒 <b>Fecha:</b> %s", formatHumanTime(rec.Timestamp)))
		if rec.Evento == "eliminada" && rec.PreviousRutaArchivo != "" {
			b.WriteString("\n\n📌 <i>Se adjunta la última foto de perfil que tenía guardada.</i>")
		}
	}

	summary := b.String()
	replyTo := 0
	if rec.PreviousTelegramMsgID > 0 && (rec.PreviousTelegramTopicID == 0 || rec.PreviousTelegramTopicID == topicID) {
		replyTo = rec.PreviousTelegramMsgID
	}

	sentMsgID, sendErr := n.sendProfilePayload(ctx, topicID, replyTo, rec, summary)
	if sendErr != nil && replyTo > 0 && isReplyTargetMissingErr(sendErr) {
		sentMsgID, sendErr = n.sendProfilePayload(ctx, topicID, 0, rec, summary)
	}
	if sendErr != nil && topicID > 0 && isThreadNotFoundErr(sendErr) {
		if n.store != nil {
			_ = n.store.DeleteTopicID(ctx, contactKey, n.profileGroupID)
		}
		if newTopicID, errTopic := n.ensureTopicWithTitle(ctx, n.profileGroupID, "Fotos de Perfil", contactKey, topicTitle); errTopic == nil && newTopicID > 0 {
			topicID = newTopicID
			sentMsgID, sendErr = n.sendProfilePayload(ctx, newTopicID, 0, rec, summary)
		}
	}

	if sendErr == nil && sentMsgID > 0 && n.store != nil && rec.Evento != "eliminada" {
		_ = n.store.UpdateProfilePicTelegramMsg(ctx, rec.IDRegistro, contactKey, topicID, sentMsgID)
	}
	return sendErr
}

func (n *Notifier) SyncProfileTopicTitle(ctx context.Context, tc *db.TrackedContact) (bool, error) {
	if tc == nil || n.profileGroupID == 0 || n.store == nil || tc.ContactoKey == "" {
		return false, nil
	}
	desired := truncateRunesNoEllipsis(BuildProfileTopicTitle(tc.Nombre, tc.Telefono, tc.Origen, tc.EsContacto, tc.Grupos), 120)
	return n.syncTopicTitle(ctx, n.profileGroupID, tc.ContactoKey, desired)
}

func (n *Notifier) SyncStatusTopicTitle(ctx context.Context, tc *db.TrackedContact) (bool, error) {
	if tc == nil || n.statusGroupID == 0 || n.store == nil || tc.ContactoKey == "" {
		return false, nil
	}
	if strings.HasPrefix(tc.ContactoKey, "grp:") || strings.EqualFold(strings.TrimSpace(tc.Origen), "grupo_perfil") {
		return false, nil
	}
	desired := truncateRunesNoEllipsis(buildTopicTitle(tc.Nombre, tc.Telefono), 120)
	return n.syncTopicTitle(ctx, n.statusGroupID, tc.ContactoKey, desired)
}

func (n *Notifier) SyncMessagesContactTopicTitle(ctx context.Context, tc *db.TrackedContact) (bool, error) {
	if tc == nil || n.messagesGroupID == 0 || n.store == nil || tc.ContactoKey == "" {
		return false, nil
	}
	if strings.HasPrefix(tc.ContactoKey, "grp:") || strings.EqualFold(strings.TrimSpace(tc.Origen), "grupo_perfil") {
		return false, nil
	}
	desired := truncateRunesNoEllipsis(buildTopicTitle(tc.Nombre, tc.Telefono), 120)
	return n.syncTopicTitle(ctx, n.messagesGroupID, tc.ContactoKey, desired)
}

func (n *Notifier) SyncMessagesGroupTopicTitle(ctx context.Context, groupJID, groupName string) (bool, error) {
	groupJID = strings.TrimSpace(groupJID)
	groupName = strings.TrimSpace(groupName)
	if n.messagesGroupID == 0 || n.store == nil || groupJID == "" || groupName == "" {
		return false, nil
	}
	desired := BuildGroupTopicTitle(groupName)
	return n.syncTopicTitle(ctx, n.messagesGroupID, "grp:"+groupJID, desired)
}

type GroupMembershipEvent struct {
	Action          string
	IsSelf          bool
	GroupJID        string
	GroupName       string
	MemberKey       string
	MemberName      string
	MemberPhone     string
	MemberOrigin    string
	MemberIsContact int
	MemberGroups    string
	ActorName       string
	ActorPhone      string
	StillTracked    bool
	ReplyToMsgID    int
	ReplyToTopicID  int
	Timestamp       int64
}

func (n *Notifier) SendGroupMembershipEvent(ctx context.Context, ev *GroupMembershipEvent) error {
	if ev == nil {
		return nil
	}

	ts := ev.Timestamp
	if ts <= 0 {
		ts = time.Now().Unix()
	}

	var b strings.Builder
	if ev.IsSelf {
		switch ev.Action {
		case "eliminado":
			b.WriteString("🚫 <b>TE ELIMINARON DEL GRUPO</b>\n")
		case "salio":
			b.WriteString("🚪 <b>SALISTE DEL GRUPO</b>\n")
		case "enlace":
			b.WriteString("🔗 <b>TE UNISTE AL GRUPO (VÍA ENLACE)</b>\n")
		case "unio":
			b.WriteString("➕ <b>TE UNISTE AL GRUPO</b>\n")
		default:
			b.WriteString("➕ <b>TE AGREGARON AL GRUPO</b>\n")
		}
	} else {
		switch ev.Action {
		case "eliminado":
			b.WriteString("🚫 <b>ELIMINADO DEL GRUPO</b>\n")
		case "salio":
			b.WriteString("🚪 <b>SALIÓ DEL GRUPO</b>\n")
		case "enlace":
			b.WriteString("🔗 <b>SE UNIÓ AL GRUPO (VÍA ENLACE)</b>\n")
		case "unio":
			b.WriteString("➕ <b>SE UNIÓ AL GRUPO</b>\n")
		default:
			b.WriteString("➕ <b>AGREGADO AL GRUPO</b>\n")
		}
	}
	b.WriteString("────────────────────\n")

	groupName := strings.TrimSpace(ev.GroupName)
	if groupName == "" {
		groupName = "Grupo de WhatsApp"
	}
	b.WriteString(fmt.Sprintf("👥 <b>Grupo:</b> %s\n", html.EscapeString(groupName)))

	if !ev.IsSelf {
		personLabel := "👤 <b>Integrante:</b>"
		if ev.MemberIsContact == 1 {
			personLabel = "👤 <b>Contacto:</b>"
		}
		displayName := cleanProfilePersonName(ev.MemberName, ev.MemberPhone)
		if displayName != "" {
			b.WriteString(fmt.Sprintf("%s %s\n", personLabel, html.EscapeString(displayName)))
		} else {
			b.WriteString(fmt.Sprintf("%s <i>Sin nombre público</i>\n", personLabel))
		}

		if tel := formatPhoneDisplay(ev.MemberPhone); tel != "" {
			b.WriteString(fmt.Sprintf("📞 <b>Teléfono:</b> %s\n", html.EscapeString(tel)))
		}
	}

	actorLabel := formatActorDisplay(ev.ActorName, ev.ActorPhone)
	switch ev.Action {
	case "eliminado":
		if actorLabel != "" {
			b.WriteString(fmt.Sprintf("👮 <b>Eliminado por:</b> %s\n", html.EscapeString(actorLabel)))
		} else {
			b.WriteString("👮 <b>Eliminado por:</b> <i>Administrador (no identificado)</i>\n")
		}
	case "salio":
		b.WriteString("ℹ️ <b>Motivo:</b> Salió por cuenta propia\n")
	case "enlace":
		b.WriteString("ℹ️ <b>Motivo:</b> Ingresó usando enlace de invitación\n")
	case "unio":
		if actorLabel != "" {
			b.WriteString(fmt.Sprintf("👮 <b>Agregado por:</b> %s\n", html.EscapeString(actorLabel)))
		} else {
			b.WriteString("ℹ️ <b>Motivo:</b> Se unió al grupo\n")
		}
	default:
		if actorLabel != "" {
			b.WriteString(fmt.Sprintf("👮 <b>Agregado por:</b> %s\n", html.EscapeString(actorLabel)))
		} else {
			b.WriteString("👮 <b>Agregado por:</b> <i>Administrador / enlace</i>\n")
		}
	}

	if ev.Action == "salio" || ev.Action == "eliminado" {
		if ev.IsSelf {
			b.WriteString("📌 <b>Seguimiento:</b> Se dejó de monitorear este grupo (su historial previo queda intacto)\n")
		} else if ev.StillTracked {
			b.WriteString("📌 <b>Seguimiento:</b> Sigue en seguimiento activo (contacto guardado, chat o grupo en común)\n")
		} else {
			b.WriteString("📌 <b>Seguimiento:</b> Dejó de monitorearse activamente (su historial de mensajes, estados y fotos previos queda intacto)\n")
		}
	}

	b.WriteString(fmt.Sprintf("🕒 <b>Fecha:</b> %s", formatHumanTime(ts)))
	summary := b.String()

	var primaryErr error
	if n.messagesGroupID != 0 && strings.TrimSpace(ev.GroupJID) != "" {
		groupTopicKey := "grp:" + strings.TrimSpace(ev.GroupJID)
		groupTopicTitle := BuildGroupTopicTitle(groupName)
		topicID, err := n.ensureTopicWithTitle(ctx, n.messagesGroupID, "Mensajes", groupTopicKey, groupTopicTitle)
		if err == nil && topicID > 0 {
			_, sendErr := n.sendMessageToChat(ctx, n.messagesGroupID, topicID, 0, summary)
			if sendErr != nil && isThreadNotFoundErr(sendErr) && n.store != nil {
				_ = n.store.DeleteTopicID(ctx, groupTopicKey, n.messagesGroupID)
				if newTopicID, errTopic := n.ensureTopicWithTitle(ctx, n.messagesGroupID, "Mensajes", groupTopicKey, groupTopicTitle); errTopic == nil && newTopicID > 0 {
					_, sendErr = n.sendMessageToChat(ctx, n.messagesGroupID, newTopicID, 0, summary)
				}
			}
			primaryErr = sendErr
		} else {
			if err != nil {
				log.Printf("[WARN] No se pudo obtener/crear tema de grupo en Mensajes (%s): %v\n", groupTopicTitle, err)
			}
			primaryErr = n.SendHTML(summary)
		}
	} else {
		primaryErr = n.SendHTML(summary)
	}

	if !ev.IsSelf && n.profileGroupID != 0 && ev.MemberKey != "" && n.store != nil {
		if ev.Action == "salio" || ev.Action == "eliminado" {
			if entry, err := n.store.GetTopicEntry(ctx, ev.MemberKey, n.profileGroupID); err == nil && entry != nil && entry.TopicID > 0 {
				replyTo := 0
				if ev.ReplyToMsgID > 0 && (ev.ReplyToTopicID == 0 || ev.ReplyToTopicID == entry.TopicID) {
					replyTo = ev.ReplyToMsgID
				}
				_, sendErr := n.sendMessageToChat(ctx, n.profileGroupID, entry.TopicID, replyTo, summary)
				if sendErr != nil && replyTo > 0 && isReplyTargetMissingErr(sendErr) {
					_, sendErr = n.sendMessageToChat(ctx, n.profileGroupID, entry.TopicID, 0, summary)
				}
				if sendErr != nil && isThreadNotFoundErr(sendErr) {
					_ = n.store.DeleteTopicID(ctx, ev.MemberKey, n.profileGroupID)
				} else if sendErr != nil && primaryErr == nil {
					primaryErr = sendErr
				}
			}
		} else {
			topicTitle := BuildProfileTopicTitle(ev.MemberName, ev.MemberPhone, ev.MemberOrigin, ev.MemberIsContact, ev.MemberGroups)
			if topicID, err := n.ensureTopicWithTitle(ctx, n.profileGroupID, "Fotos de Perfil", ev.MemberKey, topicTitle); err == nil && topicID > 0 {
				if _, sendErr := n.sendMessageToChat(ctx, n.profileGroupID, topicID, 0, summary); sendErr != nil && isThreadNotFoundErr(sendErr) {
					_ = n.store.DeleteTopicID(ctx, ev.MemberKey, n.profileGroupID)
					if newTopicID, errTopic := n.ensureTopicWithTitle(ctx, n.profileGroupID, "Fotos de Perfil", ev.MemberKey, topicTitle); errTopic == nil && newTopicID > 0 {
						_, _ = n.sendMessageToChat(ctx, n.profileGroupID, newTopicID, 0, summary)
					}
				}
			}
		}
	}

	return primaryErr
}

func formatPhoneDisplay(phone string) string {
	p := strings.TrimSpace(strings.TrimPrefix(phone, "+"))
	if p == "" {
		return ""
	}
	return "+" + p
}

func formatActorDisplay(name, phone string) string {
	cleanName := cleanProfilePersonName(name, phone)
	tel := formatPhoneDisplay(phone)
	switch {
	case cleanName != "" && tel != "" && !strings.Contains(cleanName, strings.TrimPrefix(tel, "+")):
		return fmt.Sprintf("%s (%s)", cleanName, tel)
	case cleanName != "":
		return cleanName
	case tel != "":
		return tel
	default:
		return ""
	}
}

func (n *Notifier) syncTopicTitle(ctx context.Context, groupID int64, contactKey, desired string) (bool, error) {
	if groupID == 0 || n.store == nil || contactKey == "" {
		return false, nil
	}

	n.topicMu.Lock()
	defer n.topicMu.Unlock()

	entry, err := n.store.GetTopicEntry(ctx, contactKey, groupID)
	if err != nil || entry == nil || entry.TopicID <= 0 {
		return false, err
	}
	if strings.TrimSpace(entry.NombreTema) == strings.TrimSpace(desired) {
		return false, nil
	}

	if err := n.editForumTopic(ctx, groupID, entry.TopicID, desired); err != nil {
		if isThreadNotFoundErr(err) {
			_ = n.store.DeleteTopicID(ctx, contactKey, groupID)
			return false, nil
		}
		return false, err
	}

	if err := n.store.SaveTopicID(ctx, contactKey, groupID, entry.TopicID, desired); err != nil {
		return true, err
	}
	return true, nil
}

func (n *Notifier) sendProfilePayload(ctx context.Context, topicID, replyToMsgID int, rec *db.ProfilePicRecord, summary string) (int, error) {
	filePath := rec.RutaArchivo
	if rec.Evento == "eliminada" && filePath == "" {
		filePath = rec.PreviousRutaArchivo
	}

	if filePath == "" {
		return n.sendMessageToChat(ctx, n.profileGroupID, topicID, replyToMsgID, summary)
	}

	stat, err := os.Stat(filePath)
	if err != nil || stat.Size() == 0 {
		return n.sendMessageToChat(ctx, n.profileGroupID, topicID, replyToMsgID, summary)
	}

	return n.sendMediaToChat(ctx, n.profileGroupID, topicID, replyToMsgID, "imagen", filePath, summary)
}

func (n *Notifier) ensureContactTopic(ctx context.Context, st *db.StatusRecord) (int, error) {
	contactKey := buildTopicContactKey(st.Telefono, st.RemitenteJID)
	return n.ensureTopicWithTitle(ctx, n.statusGroupID, "Estados", contactKey, buildTopicTitle(st.NombreContacto, st.Telefono))
}

func (n *Notifier) ensureTopicWithTitle(ctx context.Context, groupID int64, groupLabel, contactKey, topicTitle string) (int, error) {
	if groupID == 0 {
		return 0, nil
	}

	topicName := truncateRunesNoEllipsis(nonEmpty(topicTitle, "Contacto"), 120)

	n.topicMu.Lock()
	defer n.topicMu.Unlock()

	if n.store != nil {
		if entry, err := n.store.GetTopicEntry(ctx, contactKey, groupID); err == nil && entry != nil && entry.TopicID > 0 {
			if strings.TrimSpace(entry.NombreTema) != strings.TrimSpace(topicName) {
				if editErr := n.editForumTopic(ctx, groupID, entry.TopicID, topicName); editErr == nil {
					_ = n.store.SaveTopicID(ctx, contactKey, groupID, entry.TopicID, topicName)
				} else if !isThreadNotFoundErr(editErr) {
					log.Printf("[WARN] No se pudo renombrar tema #%d (%s): %v\n", entry.TopicID, topicName, editErr)
				}
			}
			return entry.TopicID, nil
		}
	}

	topicID, err := n.createForumTopic(ctx, groupID, topicName)
	if err != nil {
		if !n.forumHintSent[groupID] && (strings.Contains(strings.ToLower(err.Error()), "forum") || strings.Contains(strings.ToLower(err.Error()), "rights")) {
			n.forumHintSent[groupID] = true
			_ = n.SendAlert(
				fmt.Sprintf("Configura Temas en el grupo %s", groupLabel),
				fmt.Sprintf("No se pudo crear la colección '%s' en el grupo de %s (%v). Asegúrate de activar 'Temas (Topics)' en los ajustes del grupo y dar permiso de 'Administrar temas' al bot.", topicName, groupLabel, err),
			)
		}
		return 0, err
	}

	if n.store != nil {
		_ = n.store.SaveTopicID(ctx, contactKey, groupID, topicID, topicName)
	}
	return topicID, nil
}

func (n *Notifier) createForumTopic(ctx context.Context, chatID int64, name string) (int, error) {
	payload := map[string]interface{}{
		"chat_id": chatID,
		"name":    truncateRunesNoEllipsis(name, 120),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}

	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("https://api.telegram.org/bot%s/createForumTopic", n.token), bytes.NewReader(raw))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := n.httpClient.Do(req)
		if err != nil {
			return 0, err
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return 0, readErr
		}

		var apiResp tgAPIResponse
		if err := json.Unmarshal(body, &apiResp); err != nil {
			return 0, fmt.Errorf("respuesta inválida de createForumTopic: %w", err)
		}
		if apiResp.OK {
			var topic tgForumTopic
			if err := json.Unmarshal(apiResp.Result, &topic); err != nil {
				return 0, err
			}
			return topic.MessageThreadID, nil
		}

		if waitDur := extractRetryAfter(&apiResp); waitDur > 0 && attempt < 2 {
			if !sleepCtx(ctx, waitDur) {
				return 0, ctx.Err()
			}
			continue
		}
		return 0, fmt.Errorf("telegram createForumTopic: %s", apiResp.Description)
	}
	return 0, fmt.Errorf("telegram createForumTopic: límite de reintentos excedido")
}

func (n *Notifier) editForumTopic(ctx context.Context, chatID int64, topicID int, name string) error {
	payload := map[string]interface{}{
		"chat_id":           chatID,
		"message_thread_id": topicID,
		"name":              truncateRunesNoEllipsis(name, 120),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("https://api.telegram.org/bot%s/editForumTopic", n.token), bytes.NewReader(raw))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := n.httpClient.Do(req)
		if err != nil {
			return err
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return readErr
		}

		var apiResp tgAPIResponse
		if err := json.Unmarshal(body, &apiResp); err != nil {
			return fmt.Errorf("respuesta inválida de editForumTopic: %w", err)
		}
		if apiResp.OK || strings.Contains(strings.ToUpper(apiResp.Description), "TOPIC_NOT_MODIFIED") {
			return nil
		}

		if waitDur := extractRetryAfter(&apiResp); waitDur > 0 && attempt < 2 {
			if !sleepCtx(ctx, waitDur) {
				return ctx.Err()
			}
			continue
		}
		return fmt.Errorf("telegram editForumTopic: %s", apiResp.Description)
	}
	return fmt.Errorf("telegram editForumTopic: límite de reintentos excedido")
}

func (n *Notifier) sendMessageToChat(ctx context.Context, chatID int64, threadID, replyToMsgID int, text string) (int, error) {
	chunks := splitText(text, maxTelegramTextLen)
	var firstMsgID int
	for idx, chunk := range chunks {
		payload := map[string]interface{}{
			"chat_id":                  chatID,
			"text":                     chunk,
			"parse_mode":               "HTML",
			"disable_web_page_preview": true,
		}
		if threadID > 0 {
			payload["message_thread_id"] = threadID
		}
		if idx == 0 && replyToMsgID > 0 {
			payload["reply_to_message_id"] = replyToMsgID
			payload["allow_sending_without_reply"] = true
		}
		msgID, err := n.callJSONMethod(ctx, "sendMessage", payload)
		if err != nil {
			// Fallback sin HTML si falló por entidades
			delete(payload, "parse_mode")
			msgID, err = n.callJSONMethod(ctx, "sendMessage", payload)
			if err != nil {
				return firstMsgID, err
			}
		}
		if idx == 0 {
			firstMsgID = msgID
		}
	}
	return firstMsgID, nil
}

func (n *Notifier) callJSONMethod(ctx context.Context, method string, payload map[string]interface{}) (int, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("https://api.telegram.org/bot%s/%s", n.token, method), bytes.NewReader(raw))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := n.httpClient.Do(req)
		if err != nil {
			return 0, err
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return 0, readErr
		}

		var apiResp tgAPIResponse
		if err := json.Unmarshal(body, &apiResp); err != nil {
			return 0, err
		}
		if apiResp.OK {
			var sent tgSentMessage
			_ = json.Unmarshal(apiResp.Result, &sent)
			return sent.MessageID, nil
		}

		if waitDur := extractRetryAfter(&apiResp); waitDur > 0 && attempt < 2 {
			if !sleepCtx(ctx, waitDur) {
				return 0, ctx.Err()
			}
			continue
		}
		return 0, fmt.Errorf("telegram %s: %s", method, apiResp.Description)
	}
	return 0, fmt.Errorf("telegram %s: límite de reintentos excedido", method)
}

func (n *Notifier) sendMediaToChat(ctx context.Context, chatID int64, threadID, replyToMsgID int, tipo, path, caption string) (int, error) {
	ext := strings.ToLower(filepath.Ext(path))
	method, field := "sendDocument", "document"

	switch tipo {
	case "imagen":
		if ext == ".jpg" || ext == ".jpeg" || ext == ".png" {
			method, field = "sendPhoto", "photo"
		}
	case "video":
		if ext == ".mp4" || ext == ".mov" {
			method, field = "sendVideo", "video"
		}
	case "audio":
		if ext == ".ogg" || ext == ".oga" || ext == ".opus" {
			method, field = "sendVoice", "voice"
		} else {
			method, field = "sendAudio", "audio"
		}
	}

	msgID, err := n.uploadMultipart(ctx, method, field, chatID, threadID, replyToMsgID, path, caption)
	if err != nil && method != "sendDocument" && !isThreadNotFoundErr(err) && !isReplyTargetMissingErr(err) {
		return n.uploadMultipart(ctx, "sendDocument", "document", chatID, threadID, replyToMsgID, path, caption)
	}
	return msgID, err
}

func (n *Notifier) uploadMultipart(ctx context.Context, method, field string, chatID int64, threadID, replyToMsgID int, filePath, caption string) (int, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return 0, err
	}
	defer func() {
		_ = f.Close()
	}()

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	_ = writer.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	if threadID > 0 {
		_ = writer.WriteField("message_thread_id", strconv.Itoa(threadID))
	}
	if replyToMsgID > 0 {
		_ = writer.WriteField("reply_to_message_id", strconv.Itoa(replyToMsgID))
		_ = writer.WriteField("allow_sending_without_reply", "true")
	}
	if caption != "" {
		_ = writer.WriteField("caption", caption)
		_ = writer.WriteField("parse_mode", "HTML")
	}

	part, err := writer.CreateFormFile(field, filepath.Base(filePath))
	if err != nil {
		return 0, err
	}
	if _, err := io.Copy(part, f); err != nil {
		return 0, err
	}
	if err := writer.Close(); err != nil {
		return 0, err
	}

	rawBody := buf.Bytes()
	contentType := writer.FormDataContentType()

	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("https://api.telegram.org/bot%s/%s", n.token, method), bytes.NewReader(rawBody))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", contentType)

		resp, err := n.httpClient.Do(req)
		if err != nil {
			return 0, err
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return 0, readErr
		}

		var apiResp tgAPIResponse
		if err := json.Unmarshal(body, &apiResp); err != nil {
			return 0, err
		}
		if apiResp.OK {
			var sent tgSentMessage
			_ = json.Unmarshal(apiResp.Result, &sent)
			return sent.MessageID, nil
		}

		if waitDur := extractRetryAfter(&apiResp); waitDur > 0 && attempt < 2 {
			if !sleepCtx(ctx, waitDur) {
				return 0, ctx.Err()
			}
			continue
		}
		return 0, fmt.Errorf("telegram %s: %s", method, apiResp.Description)
	}
	return 0, fmt.Errorf("telegram %s: límite de reintentos excedido", method)
}

func extractRetryAfter(apiResp *tgAPIResponse) time.Duration {
	if apiResp == nil {
		return 0
	}
	if apiResp.Parameters != nil && apiResp.Parameters.RetryAfter > 0 {
		sec := apiResp.Parameters.RetryAfter + 1
		if sec > 60 {
			sec = 60
		}
		return time.Duration(sec) * time.Second
	}
	lower := strings.ToLower(apiResp.Description)
	if strings.Contains(lower, "retry after ") {
		parts := strings.Split(lower, "retry after ")
		if len(parts) >= 2 {
			fields := strings.Fields(parts[1])
			if len(fields) > 0 {
				if sec, err := strconv.Atoi(fields[0]); err == nil && sec > 0 {
					if sec > 60 {
						sec = 60
					}
					return time.Duration(sec+1) * time.Second
				}
			}
		}
	}
	return 0
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func buildTopicContactKey(phone, jid string) string {
	p := strings.TrimSpace(strings.TrimPrefix(phone, "+"))
	if p != "" {
		return "pn:" + p
	}
	return "jid:" + strings.TrimSpace(jid)
}

func cleanProfilePersonName(nombre, telefono string) string {
	cleanName := strings.TrimSpace(nombre)
	cleanPhone := strings.TrimSpace(strings.TrimPrefix(telefono, "+"))
	if cleanName == "" || cleanName == "Contacto desconocido" || cleanName == "Usuario sin nombre" {
		return ""
	}
	if cleanPhone != "" && (cleanName == cleanPhone || cleanName == "+"+cleanPhone) {
		return ""
	}
	return cleanName
}

func formatProfileOriginLabel(origen string, esContacto int, grupos string) string {
	hasGroups := strings.TrimSpace(grupos) != ""
	if esContacto == 1 {
		if hasGroups {
			return "Contacto guardado (también en grupo)"
		}
		return "Contacto guardado"
	}
	switch strings.ToLower(strings.TrimSpace(origen)) {
	case "grupo":
		return "Miembro de grupo"
	case "chat", "chat_historial", "conversacion":
		if hasGroups {
			return "Chat privado y miembro de grupo"
		}
		return "Chat privado (sin agendar)"
	case "estado":
		return "Estado de WhatsApp"
	default:
		if hasGroups {
			return "Miembro de grupo"
		}
		return "Conversación de WhatsApp"
	}
}

func BuildGroupTopicTitle(groupName string) string {
	name := strings.TrimSpace(groupName)
	if name == "" {
		name = "Grupo de WhatsApp"
	}
	return truncateRunesNoEllipsis("👥 "+name, 120)
}

func BuildMessageContactTopicTitle(nombre, telefono string) string {
	return truncateRunesNoEllipsis(buildTopicTitle(nombre, telefono), 120)
}

func BuildProfileTopicTitle(nombre, telefono, origen string, esContacto int, grupos string) string {
	if strings.EqualFold(strings.TrimSpace(origen), "grupo_perfil") {
		return BuildGroupTopicTitle(nombre)
	}

	cleanName := cleanProfilePersonName(nombre, telefono)
	cleanPhone := strings.TrimSpace(strings.TrimPrefix(telefono, "+"))

	var memberLabel string
	switch {
	case cleanName != "" && cleanPhone != "" && !strings.Contains(cleanName, cleanPhone):
		memberLabel = fmt.Sprintf("%s (+%s)", cleanName, cleanPhone)
	case cleanName != "":
		memberLabel = cleanName
	case cleanPhone != "":
		memberLabel = "+" + cleanPhone
	default:
		memberLabel = "Usuario sin nombre"
	}

	rawGroups := strings.TrimSpace(grupos)
	if rawGroups != "" && (esContacto == 0 || strings.EqualFold(strings.TrimSpace(origen), "grupo")) {
		parts := strings.Split(rawGroups, ",")
		var cleanGroups []string
		for _, p := range parts {
			if g := strings.TrimSpace(p); g != "" {
				cleanGroups = append(cleanGroups, g)
			}
		}
		if len(cleanGroups) > 0 {
			groupPrefix := cleanGroups[0]
			if len(cleanGroups) == 2 {
				groupPrefix = fmt.Sprintf("%s, %s", cleanGroups[0], cleanGroups[1])
			} else if len(cleanGroups) > 2 {
				groupPrefix = fmt.Sprintf("%s, %s +%d", cleanGroups[0], cleanGroups[1], len(cleanGroups)-2)
			}
			groupPrefix = truncateRunesNoEllipsis(groupPrefix, 44)
			return truncateRunesNoEllipsis(fmt.Sprintf("[%s] %s", groupPrefix, memberLabel), 120)
		}
	}

	return truncateRunesNoEllipsis(memberLabel, 120)
}

func truncateRunesNoEllipsis(s string, max int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= max {
		return string(runes)
	}
	if max <= 3 {
		return string(runes[:max])
	}
	return string(runes[:max-1]) + "…"
}

func buildTopicTitle(name, phone string) string {
	cleanName := cleanProfilePersonName(name, phone)
	cleanPhone := strings.TrimSpace(strings.TrimPrefix(phone, "+"))

	if cleanName != "" && cleanPhone != "" && !strings.Contains(cleanName, cleanPhone) {
		return fmt.Sprintf("%s (+%s)", cleanName, cleanPhone)
	}
	if cleanName != "" {
		return cleanName
	}
	if cleanPhone != "" {
		return "+" + cleanPhone
	}
	return "Contacto"
}

func isThreadNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "thread not found") || strings.Contains(lower, "topic_deleted")
}

func isReplyTargetMissingErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "reply") || strings.Contains(lower, "replied")
}

func resolveMessageTopicRouting(rec *db.MessageRecord) (topicKey, topicTitle string) {
	if rec == nil {
		return "", ""
	}
	if strings.TrimSpace(rec.TopicKey) != "" {
		return strings.TrimSpace(rec.TopicKey), nonEmpty(strings.TrimSpace(rec.TopicTitle), buildMessageTopicTitleFromRecord(rec))
	}
	if rec.EsGrupo == 1 || strings.HasSuffix(rec.ChatID, "@g.us") {
		chatID := strings.TrimSpace(rec.ChatID)
		if chatID == "" {
			return "", ""
		}
		return "grp:" + chatID, BuildGroupTopicTitle(rec.NombreChat)
	}
	return buildTopicContactKey(rec.Telefono, rec.ChatID), buildMessageTopicTitleFromRecord(rec)
}

func buildMessageTopicTitleFromRecord(rec *db.MessageRecord) string {
	if rec == nil {
		return "Contacto"
	}
	if rec.EsGrupo == 1 || strings.HasSuffix(rec.ChatID, "@g.us") {
		return BuildGroupTopicTitle(rec.NombreChat)
	}
	contacto, telefono := resolveDisplayContact(rec)
	if strings.HasSuffix(contacto, " (Tú)") || contacto == "Tú" {
		peer := strings.TrimSpace(strings.TrimPrefix(rec.NombreChat, "Privado con "))
		if peer != "" && peer != "Privado" {
			return truncateRunesNoEllipsis(peer, 120)
		}
	}
	return truncateRunesNoEllipsis(buildTopicTitle(contacto, telefono), 120)
}

func (n *Notifier) sendInterceptedCard(ctx context.Context, header, timeLabel string, rec *db.MessageRecord) error {
	var b strings.Builder
	b.WriteString(header)
	b.WriteString("\n────────────────────\n")

	contacto, telefono := resolveDisplayContact(rec)
	if contacto != "" {
		b.WriteString(fmt.Sprintf("👤 <b>Contacto:</b> %s\n", html.EscapeString(contacto)))
	}
	if telefono != "" {
		b.WriteString(fmt.Sprintf("📞 <b>Teléfono:</b> %s\n", html.EscapeString(telefono)))
	}

	if rec.EsGrupo == 1 || strings.HasSuffix(rec.ChatID, "@g.us") {
		grupo := strings.TrimSpace(rec.NombreChat)
		if grupo == "" {
			grupo = "Grupo de WhatsApp"
		}
		b.WriteString(fmt.Sprintf("👥 <b>Grupo:</b> %s\n", html.EscapeString(grupo)))
	} else {
		chatLabel := strings.TrimSpace(rec.NombreChat)
		if chatLabel != "" && chatLabel != contacto {
			b.WriteString(fmt.Sprintf("💬 <b>Chat:</b> %s\n", html.EscapeString(chatLabel)))
		} else {
			b.WriteString("💬 <b>Chat:</b> Privado\n")
		}
	}

	fecha := formatHumanTime(rec.Timestamp)
	b.WriteString(fmt.Sprintf("🕒 <b>%s:</b> %s\n", timeLabel, fecha))
	b.WriteString(fmt.Sprintf("📎 <b>Tipo:</b> %s", html.EscapeString(formatTipoLabel(rec.Tipo, rec.EsViewOnce == 1))))

	texto := cleanDisplayContent(rec.Contenido, rec.Tipo)
	if texto != "" {
		b.WriteString("\n\n💬 <b>Contenido:</b>\n")
		b.WriteString("<blockquote>")
		b.WriteString(html.EscapeString(texto))
		b.WriteString("</blockquote>")
	}

	summary := b.String()

	if n.messagesGroupID != 0 {
		topicKey, topicTitle := resolveMessageTopicRouting(rec)
		if topicKey != "" {
			topicID, err := n.ensureTopicWithTitle(ctx, n.messagesGroupID, "Mensajes", topicKey, topicTitle)
			if err == nil && topicID > 0 {
				sendErr := n.sendMessageRecordToTopic(ctx, topicID, rec, summary, contacto, telefono, fecha)
				if sendErr != nil && isThreadNotFoundErr(sendErr) && n.store != nil {
					_ = n.store.DeleteTopicID(ctx, topicKey, n.messagesGroupID)
					if newTopicID, errTopic := n.ensureTopicWithTitle(ctx, n.messagesGroupID, "Mensajes", topicKey, topicTitle); errTopic == nil && newTopicID > 0 {
						sendErr = n.sendMessageRecordToTopic(ctx, newTopicID, rec, summary, contacto, telefono, fecha)
					}
				}
				return sendErr
			}
			if err != nil {
				log.Printf("[WARN] No se pudo obtener/crear tema en grupo Mensajes para %s: %v\n", topicTitle, err)
			}
		}
	}

	if rec.RutaArchivo == "" {
		return n.SendHTML(summary)
	}

	stat, err := os.Stat(rec.RutaArchivo)
	if err != nil || stat.Size() == 0 {
		return n.SendHTML(summary + "\n\n⚠️ <i>El archivo multimedia no pudo recuperarse del disco.</i>")
	}

	const maxBotFileSize = 49 * 1024 * 1024
	if stat.Size() > maxBotFileSize {
		return n.SendHTML(summary + fmt.Sprintf(
			"\n\n📦 <b>Archivo guardado localmente (%s):</b>\n<code>%s</code>\n⚠️ <i>Supera el límite de 50 MB permitido por Telegram.</i>",
			FormatBytes(stat.Size()),
			html.EscapeString(filepath.Base(rec.RutaArchivo)),
		))
	}

	caption := summary
	if len([]rune(summary)) > maxTelegramCaptionLen {
		if err := n.SendHTML(summary); err != nil {
			return err
		}
		caption = fmt.Sprintf("📎 Archivo adjunto de %s (%s)",
			html.EscapeString(nonEmpty(contacto, telefono, "WhatsApp")),
			fecha,
		)
	}

	if err := n.sendMediaFile(rec.Tipo, rec.RutaArchivo, caption); err != nil {
		doc := tgbotapi.NewDocument(n.adminChatID, tgbotapi.FilePath(rec.RutaArchivo))
		doc.Caption = caption
		doc.ParseMode = tgbotapi.ModeHTML
		if _, errDoc := n.bot.Send(doc); errDoc != nil {
			return n.SendHTML(summary + fmt.Sprintf("\n\n⚠️ <i>Error adjuntando el archivo en Telegram: %v</i>", errDoc))
		}
	}

	return nil
}

func (n *Notifier) sendMessageRecordToTopic(ctx context.Context, topicID int, rec *db.MessageRecord, summary, contacto, telefono, fecha string) error {
	if rec.RutaArchivo == "" {
		_, err := n.sendMessageToChat(ctx, n.messagesGroupID, topicID, 0, summary)
		return err
	}

	stat, err := os.Stat(rec.RutaArchivo)
	if err != nil || stat.Size() == 0 {
		_, sendErr := n.sendMessageToChat(ctx, n.messagesGroupID, topicID, 0, summary+"\n\n⚠️ <i>El archivo multimedia no pudo recuperarse del disco.</i>")
		return sendErr
	}

	const maxBotFileSize = 49 * 1024 * 1024
	if stat.Size() > maxBotFileSize {
		_, sendErr := n.sendMessageToChat(ctx, n.messagesGroupID, topicID, 0, summary+fmt.Sprintf(
			"\n\n📦 <b>Archivo guardado localmente (%s):</b>\n<code>%s</code>\n⚠️ <i>Supera el límite de 50 MB permitido por Telegram.</i>",
			FormatBytes(stat.Size()),
			html.EscapeString(filepath.Base(rec.RutaArchivo)),
		))
		return sendErr
	}

	caption := summary
	if len([]rune(summary)) > maxTelegramCaptionLen {
		if _, err := n.sendMessageToChat(ctx, n.messagesGroupID, topicID, 0, summary); err != nil {
			return err
		}
		caption = fmt.Sprintf("📎 Archivo adjunto de %s (%s)",
			html.EscapeString(nonEmpty(contacto, telefono, "WhatsApp")),
			fecha,
		)
	}

	_, err = n.sendMediaToChat(ctx, n.messagesGroupID, topicID, 0, rec.Tipo, rec.RutaArchivo, caption)
	if err != nil && !isThreadNotFoundErr(err) {
		_, fallbackErr := n.sendMessageToChat(ctx, n.messagesGroupID, topicID, 0, summary+fmt.Sprintf("\n\n⚠️ <i>Error adjuntando el archivo en Telegram: %v</i>", err))
		return fallbackErr
	}
	return err
}

func resolveDisplayContact(rec *db.MessageRecord) (contacto, telefono string) {
	contacto = strings.TrimSpace(rec.NombreContacto)
	telefono = strings.TrimSpace(rec.Telefono)

	if contacto == "" && telefono == "" && rec.Remitente != "" {
		cleaned := strings.ReplaceAll(rec.Remitente, "@s.whatsapp.net", "")
		cleaned = strings.ReplaceAll(cleaned, "@lid", "")
		contacto = strings.TrimSpace(cleaned)
	}

	if telefono != "" && !strings.HasPrefix(telefono, "+") {
		telefono = "+" + telefono
	}
	return contacto, telefono
}

func cleanDisplayContent(contenido, tipo string) string {
	s := strings.TrimSpace(contenido)
	s = strings.TrimPrefix(s, "[Ver una sola vez] ")
	s = strings.TrimSpace(s)

	if tipo != "texto" && (s == "[Audio]" || s == "[Nota de voz]" || s == "[Sticker]") {
		return ""
	}
	return s
}

func formatTipoLabel(tipo string, isViewOnce bool) string {
	var base string
	switch tipo {
	case "texto":
		base = "Texto"
	case "imagen":
		base = "Imagen"
	case "video":
		base = "Video"
	case "audio":
		base = "Audio / Nota de voz"
	case "sticker":
		base = "Sticker"
	case "documento":
		base = "Documento"
	case "view_once":
		return "Multimedia (Ver una sola vez)"
	default:
		base = "Mensaje"
	}
	if isViewOnce {
		return base + " (Ver una sola vez)"
	}
	return base
}

func formatHumanTime(ts int64) string {
	t := time.Unix(ts, 0).In(time.Local)
	now := time.Now().In(time.Local)
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return "Hoy, " + t.Format("15:04:05")
	}
	return t.Format("02/01/2006 15:04:05")
}

func nonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func truncateRunes(s string, max int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= max {
		return string(runes)
	}
	return string(runes[:max]) + "..."
}

func (n *Notifier) sendMediaFile(tipo, path, caption string) error {
	ext := strings.ToLower(filepath.Ext(path))
	file := tgbotapi.FilePath(path)

	switch tipo {
	case "imagen":
		if ext == ".jpg" || ext == ".jpeg" || ext == ".png" {
			cfg := tgbotapi.NewPhoto(n.adminChatID, file)
			cfg.Caption = caption
			cfg.ParseMode = tgbotapi.ModeHTML
			_, err := n.bot.Send(cfg)
			return err
		}
	case "video":
		if ext == ".mp4" || ext == ".mov" {
			cfg := tgbotapi.NewVideo(n.adminChatID, file)
			cfg.Caption = caption
			cfg.ParseMode = tgbotapi.ModeHTML
			_, err := n.bot.Send(cfg)
			return err
		}
	case "audio":
		if ext == ".ogg" || ext == ".oga" || ext == ".opus" {
			cfg := tgbotapi.NewVoice(n.adminChatID, file)
			cfg.Caption = caption
			cfg.ParseMode = tgbotapi.ModeHTML
			_, err := n.bot.Send(cfg)
			return err
		}
		cfg := tgbotapi.NewAudio(n.adminChatID, file)
		cfg.Caption = caption
		cfg.ParseMode = tgbotapi.ModeHTML
		_, err := n.bot.Send(cfg)
		return err
	}

	doc := tgbotapi.NewDocument(n.adminChatID, file)
	doc.Caption = caption
	doc.ParseMode = tgbotapi.ModeHTML
	_, err := n.bot.Send(doc)
	return err
}

func FormatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

func splitText(text string, limit int) []string {
	runes := []rune(text)
	if len(runes) <= limit {
		return []string{text}
	}
	var parts []string
	for len(runes) > 0 {
		end := limit
		if end > len(runes) {
			end = len(runes)
		}
		parts = append(parts, string(runes[:end]))
		runes = runes[end:]
	}
	return parts
}
