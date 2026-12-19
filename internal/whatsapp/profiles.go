package whatsapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"wa-monitor-termux/internal/db"
	"wa-monitor-termux/internal/telegram"
)

type profileDiscoveryItem struct {
	jid        types.JID
	altJID     types.JID
	name       string
	phone      string
	origen     string
	esContacto int
	groupJID   string
	groupName  string
	grupos     string
}

func isTrackableUserJID(jid types.JID) bool {
	if jid.IsEmpty() || jid.User == "" {
		return false
	}
	switch jid.Server {
	case types.DefaultUserServer, types.LegacyUserServer, types.HiddenUserServer:
		return true
	default:
		return false
	}
}

func isTrackableProfileJID(jid types.JID) bool {
	if jid.IsEmpty() || jid.User == "" {
		return false
	}
	return isTrackableUserJID(jid) || jid.Server == types.GroupServer
}

func (h *Handler) normalizeUserJID(ctx context.Context, jid types.JID) types.JID {
	if jid.Server == types.HiddenUserServer && h.client.Store != nil && h.client.Store.LIDs != nil {
		if pnJID, err := h.client.Store.LIDs.GetPNForLID(ctx, jid); err == nil && !pnJID.IsEmpty() {
			return pnJID
		}
	}
	return jid
}

func buildProfileContactKey(phone, jidStr string) string {
	p := strings.TrimSpace(strings.TrimPrefix(phone, "+"))
	if p != "" {
		return "pn:" + p
	}
	return "jid:" + strings.TrimSpace(jidStr)
}

func (h *Handler) isOwnUserJID(ctx context.Context, jid types.JID) bool {
	if h.client.Store == nil || h.client.Store.ID == nil || jid.IsEmpty() {
		return false
	}
	own := h.client.Store.ID
	if jid.User == own.User && jid.Server == own.Server {
		return true
	}
	norm := h.normalizeUserJID(ctx, jid)
	return norm.User == own.User && norm.Server == own.Server
}

func (h *Handler) sameUserJID(ctx context.Context, a, b types.JID) bool {
	if a.IsEmpty() || b.IsEmpty() {
		return false
	}
	if a.User == b.User && a.Server == b.Server {
		return true
	}
	na := h.normalizeUserJID(ctx, a)
	nb := h.normalizeUserJID(ctx, b)
	return na.User == nb.User && na.Server == nb.Server
}

func (h *Handler) markGroupSelfJoin(groupJID string) {
	if groupJID == "" {
		return
	}
	h.mu.Lock()
	h.groupJoinNotify[groupJID] = time.Now()
	h.mu.Unlock()
}

func (h *Handler) wasGroupSelfJoinRecentlyNotified(groupJID string, within time.Duration) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.groupJoinNotify[groupJID]
	if !ok {
		return false
	}
	if time.Since(t) <= within {
		return true
	}
	delete(h.groupJoinNotify, groupJID)
	return false
}

func (h *Handler) isSavedAddressBookContact(ctx context.Context, jids ...types.JID) (isSaved bool, contactName string) {
	if h.client.Store == nil || h.client.Store.Contacts == nil {
		return false, ""
	}
	for _, jid := range jids {
		if jid.IsEmpty() {
			continue
		}
		c, err := h.client.Store.Contacts.GetContact(ctx, jid)
		if err != nil || !c.Found {
			continue
		}
		if strings.TrimSpace(c.FullName) != "" || strings.TrimSpace(c.FirstName) != "" {
			return true, pickFirstNonEmpty(c.FullName, c.FirstName, c.BusinessName, c.PushName)
		}
		if contactName == "" {
			contactName = pickFirstNonEmpty(c.BusinessName, c.PushName)
		}
	}
	return false, contactName
}

func (h *Handler) resolveParticipantCandidate(ctx context.Context, p types.GroupParticipant) (primary types.JID, alt types.JID) {
	if !p.PhoneNumber.IsEmpty() && (p.PhoneNumber.Server == types.DefaultUserServer || p.PhoneNumber.Server == types.LegacyUserServer) {
		return p.PhoneNumber, p.JID
	}
	norm := h.normalizeUserJID(ctx, p.JID)
	return norm, p.JID
}

func (h *Handler) StartProfileLoops(ctx context.Context) {
	h.mu.Lock()
	if h.profileLoopsStarted {
		h.mu.Unlock()
		return
	}
	h.profileLoopsStarted = true
	h.mu.Unlock()

	go h.runProfileQueueWorker(ctx)
	go h.runPeriodicProfileSync(ctx)
}

func (h *Handler) runProfileQueueWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case item := <-h.profileQueue:
			if !h.client.IsConnected() {
				continue
			}
			checkCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
			_ = h.registerAndCheckIfNew(checkCtx, item)
			cancel()

			select {
			case <-ctx.Done():
				return
			case <-time.After(1200 * time.Millisecond):
			}
		}
	}
}

func (h *Handler) runPeriodicProfileSync(ctx context.Context) {
	// Esperar a que termine la sincronización inicial de contactos/historial tras conectar.
	select {
	case <-ctx.Done():
		return
	case <-time.After(25 * time.Second):
	}

	interval := h.profileSyncInterval
	if interval < time.Hour {
		interval = 6 * time.Hour
	}

	h.syncAllProfiles(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if h.client.IsConnected() {
				h.syncAllProfiles(ctx)
			}
		}
	}
}

func (h *Handler) enqueueUserForProfileCheck(jid types.JID, pushName, origen string) {
	if !isTrackableUserJID(jid) {
		return
	}
	key := jid.String()
	h.mu.Lock()
	if h.profileSeen[key] {
		h.mu.Unlock()
		return
	}
	h.profileSeen[key] = true
	h.mu.Unlock()

	select {
	case h.profileQueue <- profileDiscoveryItem{jid: jid, name: pushName, origen: origen}:
	default:
	}
}

func (h *Handler) enqueueGroupSenderForProfileCheck(senderJID types.JID, pushName string, groupJID types.JID) {
	if !isTrackableUserJID(senderJID) || groupJID.IsEmpty() {
		return
	}
	seenKey := senderJID.String() + "|" + groupJID.String()
	h.mu.Lock()
	if h.profileSeen[seenKey] {
		h.mu.Unlock()
		return
	}
	h.profileSeen[seenKey] = true
	h.profileSeen[senderJID.String()] = true
	h.mu.Unlock()

	select {
	case h.profileQueue <- profileDiscoveryItem{
		jid:      senderJID,
		name:     pushName,
		origen:   "grupo",
		groupJID: groupJID.String(),
	}:
	default:
	}
}

func (h *Handler) registerAndCheckIfNew(ctx context.Context, item profileDiscoveryItem) error {
	if item.jid.Server == types.GroupServer && item.jid.User != "" {
		groupJID := item.jid.String()
		contactKey := "grp:" + groupJID
		groupName := pickFirstNonEmpty(item.name, item.groupName)
		if groupName == "" || groupName == "Grupo de WhatsApp" {
			if dbName, _ := h.store.GetGroupName(ctx, groupJID); dbName != "" {
				groupName = dbName
			}
		}
		if groupName == "" || groupName == "Grupo de WhatsApp" {
			if live := h.getGroupName(ctx, item.jid); live != "" && live != "Grupo de WhatsApp" {
				groupName = live
			}
		}
		groupName = pickFirstNonEmpty(groupName, "Grupo de WhatsApp")
		_, _, _ = h.store.UpsertGroupInfo(ctx, groupJID, groupName)
		_ = h.store.UpsertTrackedContact(ctx, db.TrackedContact{
			ContactoKey: contactKey,
			JID:         groupJID,
			Nombre:      groupName,
			Origen:      "grupo_perfil",
			EsContacto:  0,
		})

		existing, err := h.store.GetTrackedContact(ctx, contactKey)
		if err != nil {
			return err
		}
		if existing != nil {
			_, _ = h.notifier.SyncProfileTopicTitle(ctx, existing)
			if existing.UltimaRevision > 0 {
				return nil
			}
		}

		var prevID, prevSHA string
		var prevHasPic int
		if existing != nil {
			prevID = existing.UltimaFotoID
			prevSHA = existing.UltimoSHA256
			prevHasPic = existing.TieneFoto
		}
		_, err = h.checkAndRecordProfilePicture(ctx, contactKey, item.jid, groupName, "", prevID, prevSHA, prevHasPic, "", "")
		return err
	}

	normJID := h.normalizeUserJID(ctx, item.jid)
	if !isTrackableUserJID(normJID) {
		return nil
	}
	if h.client.Store != nil && h.client.Store.ID != nil && normJID.User == h.client.Store.ID.User && normJID.Server == h.client.Store.ID.Server {
		return nil
	}

	isSaved, savedName := h.isSavedAddressBookContact(ctx, normJID, item.jid, item.altJID)
	esContacto := item.esContacto
	origen := item.origen
	if isSaved {
		esContacto = 1
		origen = "contacto"
	}

	nombre, telefono := h.resolveContactAndPhone(ctx, normJID, pickFirstNonEmpty(savedName, item.name), false)
	if normJID != item.jid {
		altName, _ := h.resolveContactAndPhone(ctx, item.jid, pickFirstNonEmpty(savedName, item.name), false)
		if (nombre == "" || strings.HasPrefix(nombre, "+") || nombre == "Contacto desconocido") && altName != "" && altName != "Contacto desconocido" {
			nombre = altName
		}
	}

	contactKey := buildProfileContactKey(telefono, normJID.String())

	if item.groupJID != "" {
		grpName := strings.TrimSpace(item.groupName)
		if grpName == "" {
			if parsedGrp, err := types.ParseJID(item.groupJID); err == nil {
				grpName = h.getGroupName(ctx, parsedGrp)
			}
		}
		if grpName != "" {
			_, _, _ = h.store.UpsertGroupInfo(ctx, item.groupJID, grpName)
		}
		_ = h.store.AddGroupMember(ctx, item.groupJID, contactKey)
	}

	grupos := item.grupos
	if names, err := h.store.GetContactGroupNames(ctx, contactKey); err == nil && len(names) > 0 {
		grupos = strings.Join(names, ", ")
	}

	_ = h.store.UpsertTrackedContact(ctx, db.TrackedContact{
		ContactoKey: contactKey,
		JID:         normJID.String(),
		Nombre:      nombre,
		Telefono:    telefono,
		Origen:      origen,
		EsContacto:  esContacto,
		Grupos:      grupos,
	})

	existing, err := h.store.GetTrackedContact(ctx, contactKey)
	if err != nil {
		return err
	}
	if existing != nil {
		_, _ = h.notifier.SyncProfileTopicTitle(ctx, existing)
		if existing.UltimaRevision > 0 {
			return nil
		}
	}

	var prevID, prevSHA string
	var prevHasPic int
	if existing != nil {
		prevID = existing.UltimaFotoID
		prevSHA = existing.UltimoSHA256
		prevHasPic = existing.TieneFoto
	}
	_, err = h.checkAndRecordProfilePicture(ctx, contactKey, normJID, nombre, telefono, prevID, prevSHA, prevHasPic, "", "")
	return err
}

func (h *Handler) handlePictureEvent(evt *events.Picture) {
	if evt == nil || !isTrackableProfileJID(evt.JID) {
		return
	}

	go func(e *events.Picture) {
		if !e.Remove {
			time.Sleep(700 * time.Millisecond)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()

		ts := e.Timestamp.Unix()
		if ts <= 0 {
			ts = time.Now().Unix()
		}

		if e.JID.Server == types.GroupServer {
			groupJID := e.JID.String()
			contactKey := "grp:" + groupJID
			groupName := h.getGroupName(ctx, e.JID)
			if groupName == "" || groupName == "Grupo de WhatsApp" {
				if dbName, _ := h.store.GetGroupName(ctx, groupJID); dbName != "" {
					groupName = dbName
				}
			}
			groupName = pickFirstNonEmpty(groupName, "Grupo de WhatsApp")
			_, _, _ = h.store.UpsertGroupInfo(ctx, groupJID, groupName)

			var actorName, actorPhone string
			if !e.Author.IsEmpty() {
				actorIsSelf := h.isOwnUserJID(ctx, e.Author)
				actorNorm := h.normalizeUserJID(ctx, e.Author)
				actorName, actorPhone = h.resolveContactAndPhone(ctx, actorNorm, "", actorIsSelf)
				if actorNorm != e.Author && (actorName == "" || actorName == "Contacto desconocido" || strings.HasPrefix(actorName, "+")) {
					altName, _ := h.resolveContactAndPhone(ctx, e.Author, "", actorIsSelf)
					if altName != "" && altName != "Contacto desconocido" {
						actorName = altName
					}
				}
			}

			_ = h.store.UpsertTrackedContact(ctx, db.TrackedContact{
				ContactoKey: contactKey,
				JID:         groupJID,
				Nombre:      groupName,
				Origen:      "grupo_perfil",
				EsContacto:  0,
			})

			if e.Remove {
				rec, changed, err := h.store.RecordProfilePicRemoved(ctx, contactKey, groupJID, groupName, "", ts)
				if err != nil {
					log.Printf("[ERR] Error registrando eliminación de foto de grupo (%s): %v\n", contactKey, err)
					return
				}
				if changed && rec != nil {
					rec.ActorName = actorName
					rec.ActorPhone = actorPhone
					log.Printf("[GROUP-PIC-DEL] Foto eliminada del grupo %s.\n", rec.NombreContacto)
					if err := h.notifier.SendProfilePictureEvent(ctx, rec); err != nil {
						log.Printf("[ERR] Falló notificación de foto de grupo eliminada (%s): %v\n", contactKey, err)
					}
				}
				return
			}

			existing, _ := h.store.GetTrackedContact(ctx, contactKey)
			var prevID, prevSHA string
			var prevHasPic int
			if existing != nil {
				prevID = existing.UltimaFotoID
				prevSHA = existing.UltimoSHA256
				prevHasPic = existing.TieneFoto
			}

			_, err := h.checkAndRecordProfilePicture(ctx, contactKey, e.JID, groupName, "", prevID, prevSHA, prevHasPic, actorName, actorPhone)
			if err != nil {
				log.Printf("[ERR] Error procesando cambio de foto del grupo (%s): %v\n", contactKey, err)
			}
			return
		}

		normJID := h.normalizeUserJID(ctx, e.JID)
		isSaved, savedName := h.isSavedAddressBookContact(ctx, normJID, e.JID)
		nombre, telefono := h.resolveContactAndPhone(ctx, normJID, savedName, false)
		contactKey := buildProfileContactKey(telefono, normJID.String())

		esContacto := 0
		origen := "evento_vivo"
		if isSaved {
			esContacto = 1
			origen = "contacto"
		}
		grupos, _ := h.store.RefreshContactGroupsColumn(ctx, contactKey)

		_ = h.store.UpsertTrackedContact(ctx, db.TrackedContact{
			ContactoKey: contactKey,
			JID:         normJID.String(),
			Nombre:      nombre,
			Telefono:    telefono,
			Origen:      origen,
			EsContacto:  esContacto,
			Grupos:      grupos,
		})

		if e.Remove {
			rec, changed, err := h.store.RecordProfilePicRemoved(ctx, contactKey, normJID.String(), nombre, telefono, ts)
			if err != nil {
				log.Printf("[ERR] Error registrando eliminación de foto de perfil (%s): %v\n", contactKey, err)
				return
			}
			if changed && rec != nil {
				log.Printf("[PROFILE-DEL] %s (%s) eliminó su foto de perfil.\n", rec.NombreContacto, rec.Telefono)
				if err := h.notifier.SendProfilePictureEvent(ctx, rec); err != nil {
					log.Printf("[ERR] Falló notificación de foto eliminada (%s): %v\n", contactKey, err)
				}
			}
			return
		}

		existing, _ := h.store.GetTrackedContact(ctx, contactKey)
		var prevID, prevSHA string
		var prevHasPic int
		if existing != nil {
			prevID = existing.UltimaFotoID
			prevSHA = existing.UltimoSHA256
			prevHasPic = existing.TieneFoto
		}

		_, err := h.checkAndRecordProfilePicture(ctx, contactKey, normJID, nombre, telefono, prevID, prevSHA, prevHasPic, "", "")
		if err != nil {
			log.Printf("[ERR] Error procesando cambio de foto de perfil (%s): %v\n", contactKey, err)
		}
	}(evt)
}

func (h *Handler) handleContactEvent(evt *events.Contact) {
	if evt == nil || !isTrackableUserJID(evt.JID) {
		return
	}

	go func(e *events.Contact) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		normJID := h.normalizeUserJID(ctx, e.JID)
		if !isTrackableUserJID(normJID) || h.isOwnUserJID(ctx, normJID) {
			return
		}

		if e.Action != nil {
			hint := pickFirstNonEmpty(e.Action.GetFullName(), e.Action.GetFirstName())
			nombre, telefono := h.resolveContactAndPhone(ctx, normJID, hint, false)
			if hint != "" {
				nombre = hint
			}
			contactKey := buildProfileContactKey(telefono, normJID.String())
			grupos, _ := h.store.RefreshContactGroupsColumn(ctx, contactKey)

			_ = h.store.UpsertTrackedContact(ctx, db.TrackedContact{
				ContactoKey: contactKey,
				JID:         normJID.String(),
				Nombre:      nombre,
				Telefono:    telefono,
				Origen:      "contacto",
				EsContacto:  1,
				Grupos:      grupos,
			})

			if tc, err := h.store.GetTrackedContact(ctx, contactKey); err == nil && tc != nil {
				if renamed, _ := h.notifier.SyncProfileTopicTitle(ctx, tc); renamed {
					log.Printf("[CONTACT-SYNC] Tema de perfil actualizado para %s (%s).\n", tc.Nombre, tc.Telefono)
				}
				if renamed, _ := h.notifier.SyncStatusTopicTitle(ctx, tc); renamed {
					log.Printf("[CONTACT-SYNC] Tema de estado actualizado para %s (%s).\n", tc.Nombre, tc.Telefono)
				}
				if renamed, _ := h.notifier.SyncMessagesContactTopicTitle(ctx, tc); renamed {
					log.Printf("[CONTACT-SYNC] Tema de mensajes actualizado para %s (%s).\n", tc.Nombre, tc.Telefono)
				}
				if !e.FromFullSync && tc.UltimaRevision == 0 {
					_, _ = h.checkAndRecordProfilePicture(ctx, tc.ContactoKey, normJID, tc.Nombre, tc.Telefono, tc.UltimaFotoID, tc.UltimoSHA256, tc.TieneFoto, "", "")
				}
			}
			return
		}

		// Contacto eliminado de la agenda del teléfono
		nombre, telefono := h.resolveContactAndPhone(ctx, normJID, "", false)
		contactKey := buildProfileContactKey(telefono, normJID.String())
		existing, err := h.store.GetTrackedContact(ctx, contactKey)
		if err != nil || existing == nil {
			return
		}

		newOrigen := "chat"
		if strings.TrimSpace(existing.Grupos) != "" {
			newOrigen = "grupo"
		}
		_ = h.store.UpdateContactSavedStatus(ctx, contactKey, nombre, newOrigen, 0)
		if updated, uErr := h.store.GetTrackedContact(ctx, contactKey); uErr == nil && updated != nil {
			_, _ = h.notifier.SyncProfileTopicTitle(ctx, updated)
			_, _ = h.notifier.SyncStatusTopicTitle(ctx, updated)
			_, _ = h.notifier.SyncMessagesContactTopicTitle(ctx, updated)
		}
	}(evt)
}

func (h *Handler) handlePushNameEvent(evt *events.PushName) {
	if evt == nil || !isTrackableUserJID(evt.JID) || strings.TrimSpace(evt.NewPushName) == "" {
		return
	}

	go func(e *events.PushName) {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()

		normJID := h.normalizeUserJID(ctx, e.JID)
		if !isTrackableUserJID(normJID) || h.isOwnUserJID(ctx, normJID) {
			return
		}

		isSaved, _ := h.isSavedAddressBookContact(ctx, normJID, e.JID, e.JIDAlt)
		if isSaved {
			return
		}

		_, telefono := h.resolveContactAndPhone(ctx, normJID, e.NewPushName, false)
		contactKey := buildProfileContactKey(telefono, normJID.String())

		existing, err := h.store.GetTrackedContact(ctx, contactKey)
		if err != nil || existing == nil || existing.EsContacto == 1 {
			return
		}

		_ = h.store.UpsertTrackedContact(ctx, db.TrackedContact{
			ContactoKey: contactKey,
			JID:         normJID.String(),
			Nombre:      strings.TrimSpace(e.NewPushName),
			Telefono:    telefono,
			Origen:      existing.Origen,
			EsContacto:  0,
			Grupos:      existing.Grupos,
		})

		if updated, uErr := h.store.GetTrackedContact(ctx, contactKey); uErr == nil && updated != nil {
			_, _ = h.notifier.SyncProfileTopicTitle(ctx, updated)
			_, _ = h.notifier.SyncStatusTopicTitle(ctx, updated)
			_, _ = h.notifier.SyncMessagesContactTopicTitle(ctx, updated)
		}
	}(evt)
}

func (h *Handler) handleGroupInfoEvent(evt *events.GroupInfo) {
	if evt == nil || evt.JID.IsEmpty() {
		return
	}

	hasRename := evt.Name != nil && strings.TrimSpace(evt.Name.Name) != ""
	hasJoins := len(evt.Join) > 0
	hasLeaves := len(evt.Leave) > 0
	if !hasRename && !hasJoins && !hasLeaves {
		return
	}

	go func(e *events.GroupInfo) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()

		groupJID := e.JID.String()
		ts := e.Timestamp.Unix()
		if ts <= 0 {
			ts = time.Now().Unix()
		}

		// Detectar si tú mismo saliste o fuiste eliminado antes de consultar metadata del grupo
		selfLeft := false
		for _, leftJID := range e.Leave {
			if h.isOwnUserJID(ctx, leftJID) {
				selfLeft = true
				break
			}
		}

		var groupName string
		if e.Name != nil && strings.TrimSpace(e.Name.Name) != "" {
			groupName = strings.TrimSpace(e.Name.Name)
			h.setCachedGroupName(groupJID, groupName)
			if !selfLeft {
				prevName, changed, err := h.store.UpsertGroupInfo(ctx, groupJID, groupName)
				if err != nil {
					log.Printf("[ERR] Error actualizando nombre del grupo %s: %v\n", groupJID, err)
				} else if changed {
					log.Printf("[GROUP-RENAME] Grupo %s cambió de nombre (%q -> %q). Actualizando temas en Telegram...\n", groupJID, prevName, groupName)
					h.refreshGroupMemberTopics(ctx, groupJID)
				}
			}
		} else {
			if dbName, _ := h.store.GetGroupName(ctx, groupJID); dbName != "" {
				groupName = dbName
			}
			if !selfLeft {
				liveName := h.getGroupName(ctx, e.JID)
				if liveName != "" && liveName != "Grupo de WhatsApp" {
					groupName = liveName
					_, _, _ = h.store.UpsertGroupInfo(ctx, groupJID, groupName)
				}
			}
			if groupName == "" {
				groupName = "Grupo de WhatsApp"
			}
		}

		// Resolver quién ejecutó la acción (por quién fue agregado o eliminado)
		var actorRawJID, actorNormJID types.JID
		if e.SenderPN != nil && !e.SenderPN.IsEmpty() {
			actorNormJID = h.normalizeUserJID(ctx, *e.SenderPN)
		}
		if e.Sender != nil && !e.Sender.IsEmpty() {
			actorRawJID = *e.Sender
			if actorNormJID.IsEmpty() {
				actorNormJID = h.normalizeUserJID(ctx, actorRawJID)
			}
		}

		var actorName, actorPhone string
		if !actorNormJID.IsEmpty() {
			actorIsSelf := h.isOwnUserJID(ctx, actorNormJID) || (!actorRawJID.IsEmpty() && h.isOwnUserJID(ctx, actorRawJID))
			actorName, actorPhone = h.resolveContactAndPhone(ctx, actorNormJID, strings.TrimSpace(e.Notify), actorIsSelf)
			if !actorRawJID.IsEmpty() && actorRawJID != actorNormJID && (actorName == "" || actorName == "Contacto desconocido" || strings.HasPrefix(actorName, "+")) {
				altName, _ := h.resolveContactAndPhone(ctx, actorRawJID, strings.TrimSpace(e.Notify), actorIsSelf)
				if altName != "" && altName != "Contacto desconocido" {
					actorName = altName
				}
			}
		}

		if selfLeft {
			action := "salio"
			if !actorNormJID.IsEmpty() && !h.isOwnUserJID(ctx, actorNormJID) && (actorRawJID.IsEmpty() || !h.isOwnUserJID(ctx, actorRawJID)) {
				action = "eliminado"
			}
			log.Printf("[GROUP-LEAVE] Evento (%s) para tu cuenta en el grupo %s (%s). Eliminándolo del seguimiento...\n", action, groupName, groupJID)
			if err := h.store.RemoveGroup(ctx, groupJID); err != nil {
				log.Printf("[ERR] Error limpiando grupo abandonado %s: %v\n", groupJID, err)
			}
			if err := h.notifier.SendGroupMembershipEvent(ctx, &telegram.GroupMembershipEvent{
				Action:     action,
				IsSelf:     true,
				GroupJID:   groupJID,
				GroupName:  groupName,
				ActorName:  actorName,
				ActorPhone: actorPhone,
				Timestamp:  ts,
			}); err != nil {
				log.Printf("[ERR] Error notificando salida propia de grupo %s: %v\n", groupJID, err)
			}
			return
		}

		// Procesar integrantes que salieron o fueron eliminados del grupo
		for idx, leftJID := range e.Leave {
			if ctx.Err() != nil {
				return
			}
			if !isTrackableUserJID(leftJID) || h.isOwnUserJID(ctx, leftJID) {
				continue
			}

			normLeft := h.normalizeUserJID(ctx, leftJID)
			isSaved, savedName := h.isSavedAddressBookContact(ctx, normLeft, leftJID)
			memberName, memberPhone := h.resolveContactAndPhone(ctx, normLeft, savedName, false)
			if normLeft != leftJID && (memberName == "" || memberName == "Contacto desconocido" || strings.HasPrefix(memberName, "+")) {
				altName, _ := h.resolveContactAndPhone(ctx, leftJID, savedName, false)
				if altName != "" && altName != "Contacto desconocido" {
					memberName = altName
				}
			}
			if isSaved && savedName != "" {
				memberName = savedName
			}

			contactKey := buildProfileContactKey(memberPhone, normLeft.String())
			existing, _ := h.store.GetTrackedContact(ctx, contactKey)
			if existing == nil && leftJID != normLeft {
				altKey := buildProfileContactKey("", leftJID.String())
				if altExisting, _ := h.store.GetTrackedContact(ctx, altKey); altExisting != nil {
					existing = altExisting
					contactKey = altKey
				}
			}

			var replyMsgID, replyTopicID int
			memberOrigin := "grupo"
			memberIsContact := 0
			if isSaved {
				memberIsContact = 1
				memberOrigin = "contacto"
			}
			if existing != nil {
				if existing.Nombre != "" && (memberName == "" || memberName == "Contacto desconocido" || strings.HasPrefix(memberName, "+")) {
					memberName = existing.Nombre
				}
				if existing.Telefono != "" && memberPhone == "" {
					memberPhone = existing.Telefono
				}
				memberOrigin = existing.Origen
				memberIsContact = existing.EsContacto
				replyMsgID = existing.UltimoTelegramMsgID
				replyTopicID = existing.UltimoTelegramTopicID
			}

			stillTracked, updated, remErr := h.store.RemoveGroupMember(ctx, groupJID, contactKey)
			if remErr != nil {
				log.Printf("[ERR] Error quitando miembro %s del grupo %s: %v\n", contactKey, groupJID, remErr)
			}
			if stillTracked && updated != nil {
				_, _ = h.notifier.SyncProfileTopicTitle(ctx, updated)
			}

			action := "salio"
			isSelfAction := h.sameUserJID(ctx, actorNormJID, leftJID) ||
				(!actorRawJID.IsEmpty() && h.sameUserJID(ctx, actorRawJID, leftJID)) ||
				(actorPhone != "" && memberPhone != "" && strings.TrimPrefix(actorPhone, "+") == strings.TrimPrefix(memberPhone, "+"))
			if !actorNormJID.IsEmpty() && !isSelfAction {
				action = "eliminado"
			}

			log.Printf("[GROUP-%s] %s (%s) en %s (por=%s)\n", strings.ToUpper(action), memberName, memberPhone, groupName, actorName)
			if err := h.notifier.SendGroupMembershipEvent(ctx, &telegram.GroupMembershipEvent{
				Action:          action,
				IsSelf:          false,
				GroupJID:        groupJID,
				GroupName:       groupName,
				MemberKey:       contactKey,
				MemberName:      memberName,
				MemberPhone:     memberPhone,
				MemberOrigin:    memberOrigin,
				MemberIsContact: memberIsContact,
				ActorName:       actorName,
				ActorPhone:      actorPhone,
				StillTracked:    stillTracked,
				ReplyToMsgID:    replyMsgID,
				ReplyToTopicID:  replyTopicID,
				Timestamp:       ts,
			}); err != nil {
				log.Printf("[ERR] Error enviando notificación de salida de grupo (%s): %v\n", contactKey, err)
			}

			if idx+1 < len(e.Leave) {
				if !sleepCtx(ctx, 450*time.Millisecond) {
					return
				}
			}
		}

		// Procesar integrantes agregados o que se unieron al grupo
		for idx, joinJID := range e.Join {
			if ctx.Err() != nil {
				return
			}

			if h.isOwnUserJID(ctx, joinJID) {
				h.markGroupSelfJoin(groupJID)
				action := "agregado"
				if strings.EqualFold(strings.TrimSpace(e.JoinReason), "invite") {
					action = "enlace"
				} else if actorNormJID.IsEmpty() || h.isOwnUserJID(ctx, actorNormJID) || (!actorRawJID.IsEmpty() && h.isOwnUserJID(ctx, actorRawJID)) {
					action = "unio"
				}
				log.Printf("[GROUP-JOIN] Tu cuenta ingresó al grupo %s (%s) [%s]\n", groupName, groupJID, action)
				if err := h.notifier.SendGroupMembershipEvent(ctx, &telegram.GroupMembershipEvent{
					Action:     action,
					IsSelf:     true,
					GroupJID:   groupJID,
					GroupName:  groupName,
					ActorName:  actorName,
					ActorPhone: actorPhone,
					Timestamp:  ts,
				}); err != nil {
					log.Printf("[ERR] Error notificando ingreso propio a grupo %s: %v\n", groupJID, err)
				}
				continue
			}

			if !isTrackableUserJID(joinJID) {
				continue
			}
			normJoin := h.normalizeUserJID(ctx, joinJID)
			if !isTrackableUserJID(normJoin) || h.isOwnUserJID(ctx, normJoin) {
				continue
			}

			_ = h.registerAndCheckIfNew(ctx, profileDiscoveryItem{
				jid:       joinJID,
				origen:    "grupo",
				groupJID:  groupJID,
				groupName: groupName,
			})

			isSaved, savedName := h.isSavedAddressBookContact(ctx, normJoin, joinJID)
			memberName, memberPhone := h.resolveContactAndPhone(ctx, normJoin, savedName, false)
			if normJoin != joinJID && (memberName == "" || memberName == "Contacto desconocido" || strings.HasPrefix(memberName, "+")) {
				altName, _ := h.resolveContactAndPhone(ctx, joinJID, savedName, false)
				if altName != "" && altName != "Contacto desconocido" {
					memberName = altName
				}
			}
			if isSaved && savedName != "" {
				memberName = savedName
			}

			contactKey := buildProfileContactKey(memberPhone, normJoin.String())
			tc, _ := h.store.GetTrackedContact(ctx, contactKey)
			if tc == nil && joinJID != normJoin {
				altKey := buildProfileContactKey("", joinJID.String())
				if altTC, _ := h.store.GetTrackedContact(ctx, altKey); altTC != nil {
					tc = altTC
					contactKey = altKey
				}
			}

			memberOrigin := "grupo"
			memberIsContact := 0
			memberGroups := groupName
			if isSaved {
				memberIsContact = 1
				memberOrigin = "contacto"
			}
			if tc != nil {
				if tc.Nombre != "" {
					memberName = tc.Nombre
				}
				if tc.Telefono != "" {
					memberPhone = tc.Telefono
				}
				memberOrigin = tc.Origen
				memberIsContact = tc.EsContacto
				if tc.Grupos != "" {
					memberGroups = tc.Grupos
				}
			}

			action := "agregado"
			isSelfAction := h.sameUserJID(ctx, actorNormJID, joinJID) ||
				(!actorRawJID.IsEmpty() && h.sameUserJID(ctx, actorRawJID, joinJID)) ||
				(actorPhone != "" && memberPhone != "" && strings.TrimPrefix(actorPhone, "+") == strings.TrimPrefix(memberPhone, "+"))

			if strings.EqualFold(strings.TrimSpace(e.JoinReason), "invite") {
				action = "enlace"
			} else if actorNormJID.IsEmpty() || isSelfAction {
				action = "unio"
			}

			log.Printf("[GROUP-%s] %s (%s) en %s (por=%s)\n", strings.ToUpper(action), memberName, memberPhone, groupName, actorName)
			if err := h.notifier.SendGroupMembershipEvent(ctx, &telegram.GroupMembershipEvent{
				Action:          action,
				IsSelf:          false,
				GroupJID:        groupJID,
				GroupName:       groupName,
				MemberKey:       contactKey,
				MemberName:      memberName,
				MemberPhone:     memberPhone,
				MemberOrigin:    memberOrigin,
				MemberIsContact: memberIsContact,
				MemberGroups:    memberGroups,
				ActorName:       actorName,
				ActorPhone:      actorPhone,
				Timestamp:       ts,
			}); err != nil {
				log.Printf("[ERR] Error enviando notificación de ingreso a grupo (%s): %v\n", contactKey, err)
			}

			if idx+1 < len(e.Join) {
				if !sleepCtx(ctx, 450*time.Millisecond) {
					return
				}
			}
		}
	}(evt)
}

func (h *Handler) handleJoinedGroupEvent(evt *events.JoinedGroup) {
	if evt == nil || evt.JID.IsEmpty() {
		return
	}

	go func(e *events.JoinedGroup) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		groupJID := e.JID.String()
		groupName := strings.TrimSpace(e.GroupName.Name)
		if groupName != "" {
			h.setCachedGroupName(groupJID, groupName)
		}
		_, changed, err := h.store.UpsertGroupInfo(ctx, groupJID, groupName)
		if err == nil && changed {
			h.refreshGroupMemberTopics(ctx, groupJID)
		}

		select {
		case h.profileQueue <- profileDiscoveryItem{
			jid:    e.JID,
			name:   groupName,
			origen: "grupo_perfil",
		}:
		default:
		}

		for _, p := range e.Participants {
			primary, alt := h.resolveParticipantCandidate(ctx, p)
			if !isTrackableUserJID(primary) {
				continue
			}
			select {
			case h.profileQueue <- profileDiscoveryItem{
				jid:       primary,
				altJID:    alt,
				name:      p.DisplayName,
				origen:    "grupo",
				groupJID:  groupJID,
				groupName: groupName,
			}:
			default:
			}
		}

		// Esperar brevemente por si también llega events.GroupInfo con el remitente exacto (Sender/SenderPN)
		if !strings.EqualFold(strings.TrimSpace(e.Type), "new") && !h.wasGroupSelfJoinRecentlyNotified(groupJID, 20*time.Second) {
			if !sleepCtx(ctx, 1500*time.Millisecond) {
				return
			}
			if !h.wasGroupSelfJoinRecentlyNotified(groupJID, 20*time.Second) {
				h.markGroupSelfJoin(groupJID)
				action := "agregado"
				if strings.EqualFold(strings.TrimSpace(e.Reason), "invite") {
					action = "enlace"
				}
				if err := h.notifier.SendGroupMembershipEvent(ctx, &telegram.GroupMembershipEvent{
					Action:    action,
					IsSelf:    true,
					GroupJID:  groupJID,
					GroupName: pickFirstNonEmpty(groupName, "Grupo de WhatsApp"),
					Timestamp: time.Now().Unix(),
				}); err != nil {
					log.Printf("[ERR] Error notificando unión a grupo %s: %v\n", groupJID, err)
				}
			}
		}
	}(evt)
}

func (h *Handler) refreshGroupMemberTopics(ctx context.Context, groupJID string) {
	if dbName, _ := h.store.GetGroupName(ctx, groupJID); dbName != "" {
		_ = h.store.UpsertTrackedContact(ctx, db.TrackedContact{
			ContactoKey: "grp:" + groupJID,
			JID:         groupJID,
			Nombre:      dbName,
			Origen:      "grupo_perfil",
			EsContacto:  0,
		})
		if grpTC, err := h.store.GetTrackedContact(ctx, "grp:"+groupJID); err == nil && grpTC != nil {
			_, _ = h.notifier.SyncProfileTopicTitle(ctx, grpTC)
		}
		_, _ = h.notifier.SyncMessagesGroupTopicTitle(ctx, groupJID, dbName)
	}

	members, err := h.store.ListGroupMemberContacts(ctx, groupJID)
	if err != nil {
		log.Printf("[ERR] Error leyendo miembros de grupo %s para renombrar temas: %v\n", groupJID, err)
		return
	}

	var renamedCount int
	for i := range members {
		if ctx.Err() != nil {
			return
		}
		m := members[i]
		if updatedGroups, gErr := h.store.RefreshContactGroupsColumn(ctx, m.ContactoKey); gErr == nil && updatedGroups != "" {
			m.Grupos = updatedGroups
		}
		renamed, err := h.notifier.SyncProfileTopicTitle(ctx, &m)
		if err != nil {
			log.Printf("[WARN] No se pudo actualizar título de tema para %s: %v\n", m.ContactoKey, err)
			continue
		}
		if renamed {
			renamedCount++
			if !sleepCtx(ctx, 500*time.Millisecond) {
				return
			}
		}
	}
	if renamedCount > 0 {
		log.Printf("[GROUP-RENAME] %d temas actualizados en Telegram para el grupo %s.\n", renamedCount, groupJID)
	}
}

func (h *Handler) handleHistorySync(evt *events.HistorySync) {
	if evt == nil || evt.Data == nil {
		return
	}

	syncType := strings.ToUpper(evt.Data.GetSyncType().String())
	if syncType == "PUSH_NAME" || syncType == "INITIAL_STATUS_V3" {
		return
	}

	convs := evt.Data.GetConversations()
	if len(convs) == 0 {
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()

		for _, conv := range convs {
			rawID := conv.GetID()
			if rawID == "" {
				continue
			}
			jid, err := types.ParseJID(rawID)
			if err != nil {
				continue
			}
			if jid.Server == types.GroupServer {
				// No importar grupos desde HistorySync: puede incluir grupos antiguos de los que ya saliste.
				continue
			}
			if !isTrackableUserJID(jid) {
				continue
			}

			// WhatsApp envía stubs de conversación vacíos (0 mensajes) para contactos o ex-participantes de grupos.
			// Solo registrar como conversación real si tiene al menos un mensaje real y actividad registrada.
			if len(conv.GetMessages()) == 0 || (conv.GetLastMsgTimestamp() == 0 && conv.GetConversationTimestamp() == 0) {
				continue
			}
			hasRealMsg := false
			for _, hm := range conv.GetMessages() {
				if hm != nil && hm.GetMessage() != nil && hm.GetMessage().GetMessage() != nil {
					hasRealMsg = true
					break
				}
			}
			if !hasRealMsg {
				continue
			}

			normJID := h.normalizeUserJID(ctx, jid)
			if !isTrackableUserJID(normJID) {
				continue
			}

			isSaved, savedName := h.isSavedAddressBookContact(ctx, normJID, jid)
			esContacto := 0
			origen := "chat_historial"
			if isSaved {
				esContacto = 1
				origen = "contacto"
			}

			nombre, telefono := h.resolveContactAndPhone(ctx, normJID, pickFirstNonEmpty(savedName, conv.GetName()), false)
			contactKey := buildProfileContactKey(telefono, normJID.String())
			grupos, _ := h.store.RefreshContactGroupsColumn(ctx, contactKey)
			_ = h.store.UpsertTrackedContact(ctx, db.TrackedContact{
				ContactoKey: contactKey,
				JID:         normJID.String(),
				Nombre:      nombre,
				Telefono:    telefono,
				Origen:      origen,
				EsContacto:  esContacto,
				Grupos:      grupos,
			})
		}
	}()
}

func (h *Handler) syncAllProfiles(ctx context.Context) {
	if !h.profileSyncMu.TryLock() {
		return
	}
	defer h.profileSyncMu.Unlock()

	if !h.client.IsConnected() {
		return
	}

	log.Println("[PROFILE] Iniciando descubrimiento y sincronización de fotos de perfil (contactos, chats y grupos)...")

	discovered := make(map[string]profileDiscoveryItem)
	memberGroupSet := make(map[string]map[string]bool)

	addCandidate := func(jid, altJID types.JID, hintName, origen string, esContacto int, groupName string) string {
		if !isTrackableUserJID(jid) {
			return ""
		}
		norm := h.normalizeUserJID(ctx, jid)
		if !isTrackableUserJID(norm) {
			return ""
		}
		if h.client.Store != nil && h.client.Store.ID != nil && norm.User == h.client.Store.ID.User && norm.Server == h.client.Store.ID.Server {
			return ""
		}

		isSaved, savedName := h.isSavedAddressBookContact(ctx, norm, jid, altJID)
		if isSaved {
			esContacto = 1
			origen = "contacto"
		}

		bestHint := pickFirstNonEmpty(savedName, hintName)
		nombre, telefono := h.resolveContactAndPhone(ctx, norm, bestHint, false)
		if norm != jid && (nombre == "" || nombre == "Contacto desconocido" || strings.HasPrefix(nombre, "+")) {
			altName, _ := h.resolveContactAndPhone(ctx, jid, bestHint, false)
			if altName != "" && altName != "Contacto desconocido" {
				nombre = altName
			}
		}

		key := buildProfileContactKey(telefono, norm.String())
		if groupName != "" {
			if memberGroupSet[key] == nil {
				memberGroupSet[key] = make(map[string]bool)
			}
			memberGroupSet[key][groupName] = true
		}

		if cur, exists := discovered[key]; exists {
			if cur.name == "" || cur.name == "Contacto desconocido" || strings.HasPrefix(cur.name, "+") {
				if nombre != "" && nombre != "Contacto desconocido" {
					cur.name = nombre
				}
			}
			if esContacto == 1 {
				cur.esContacto = 1
				cur.origen = "contacto"
			} else if cur.esContacto == 0 {
				if cur.origen == "perfil_cache" && (origen == "chat" || origen == "grupo") {
					cur.origen = origen
				} else if cur.origen == "grupo" && origen == "chat" {
					cur.origen = "chat"
				}
			}
			discovered[key] = cur
			return key
		}

		discovered[key] = profileDiscoveryItem{
			jid:        norm,
			name:       nombre,
			phone:      telefono,
			origen:     origen,
			esContacto: esContacto,
		}
		return key
	}

	// 1. Únicamente contactos reales agendados en session.db (no caché de PushNames de ex-grupos)
	if h.client.Store != nil && h.client.Store.Contacts != nil {
		if contacts, err := h.client.Store.Contacts.GetAllContacts(ctx); err == nil {
			for jid, info := range contacts {
				isSaved := strings.TrimSpace(info.FullName) != "" || strings.TrimSpace(info.FirstName) != ""
				if !isSaved {
					continue
				}
				hint := pickFirstNonEmpty(info.FullName, info.FirstName, info.BusinessName, info.PushName)
				addCandidate(jid, types.EmptyJID, hint, "contacto", 1, "")
			}
		} else {
			log.Printf("[WARN] No se pudieron listar contactos para fotos de perfil: %v\n", err)
		}
	}

	// 2. Conversaciones existentes en historial.db (no contactos con los que hay chat privado)
	if chatIDs, err := h.store.ListMessageChatJIDs(ctx); err == nil {
		for _, raw := range chatIDs {
			if jid, parseErr := types.ParseJID(raw); parseErr == nil {
				addCandidate(jid, types.EmptyJID, "", "chat", 0, "")
			}
		}
	}

	// 3. Únicamente miembros de los grupos en los que participas actualmente
	grpCtx, grpCancel := context.WithTimeout(ctx, 45*time.Second)
	groups, groupsErr := h.client.GetJoinedGroups(grpCtx)
	grpCancel()
	groupMemberKeys := make(map[string][]string)
	activeGroupNames := make(map[string]string)
	var activeGroupJIDs []string
	if groupsErr == nil {
		for _, grp := range groups {
			if grp == nil || grp.JID.IsEmpty() || len(grp.Participants) == 0 {
				continue
			}
			grpJID := grp.JID.String()
			activeGroupJIDs = append(activeGroupJIDs, grpJID)
			grpName := strings.TrimSpace(grp.GroupName.Name)
			if grpName != "" {
				h.setCachedGroupName(grpJID, grpName)
			}
			activeGroupNames[grpJID] = pickFirstNonEmpty(grpName, "Grupo de WhatsApp")
			prevName, changed, _ := h.store.UpsertGroupInfo(ctx, grpJID, grpName)
			if changed {
				log.Printf("[GROUP-RENAME] Detectado nuevo nombre del grupo %s: %q -> %q\n", grpJID, prevName, grpName)
			}

			// Incluir también la foto de perfil del propio grupo para rastrear su historial
			discovered["grp:"+grpJID] = profileDiscoveryItem{
				jid:        grp.JID,
				name:       activeGroupNames[grpJID],
				origen:     "grupo_perfil",
				esContacto: 0,
			}

			var keysForGroup []string
			for _, p := range grp.Participants {
				primary, alt := h.resolveParticipantCandidate(ctx, p)
				key := addCandidate(primary, alt, p.DisplayName, "grupo", 0, grpName)
				if key != "" {
					keysForGroup = append(keysForGroup, key)
				}
			}
			groupMemberKeys[grpJID] = keysForGroup
		}
	} else {
		log.Printf("[WARN] No se pudieron listar los grupos unidos para fotos de perfil: %v\n", groupsErr)
	}

	// Guardar grupos activos y relaciones de miembros
	for grpJID, memberKeys := range groupMemberKeys {
		if ctx.Err() != nil {
			return
		}
		if err := h.store.SetGroupMembers(ctx, grpJID, memberKeys); err != nil {
			log.Printf("[WARN] No se pudieron guardar miembros del grupo %s: %v\n", grpJID, err)
		}
	}

	// Depurar grupos en los que ya no estás y limpiar seguimiento de ex-miembros sin vínculo activo
	if groupsErr == nil {
		if err := h.store.PruneInactiveGroups(ctx, activeGroupJIDs); err != nil {
			log.Printf("[WARN] No se pudieron depurar grupos inactivos: %v\n", err)
		}
	}

	// Guardar todos los contactos descubiertos en SQLite con su lista de grupos activos
	for key, item := range discovered {
		if ctx.Err() != nil {
			return
		}
		var groupList []string
		for g := range memberGroupSet[key] {
			if strings.TrimSpace(g) != "" {
				groupList = append(groupList, g)
			}
		}
		sort.Slice(groupList, func(i, j int) bool {
			return strings.ToLower(groupList[i]) < strings.ToLower(groupList[j])
		})
		item.grupos = strings.Join(groupList, ", ")

		_ = h.store.UpsertTrackedContact(ctx, db.TrackedContact{
			ContactoKey: key,
			JID:         item.jid.String(),
			Nombre:      item.name,
			Telefono:    item.phone,
			Origen:      item.origen,
			EsContacto:  item.esContacto,
			Grupos:      item.grupos,
		})
	}

	// Leer lista completa ordenada por antigüedad de revisión
	allTracked, err := h.store.ListTrackedContacts(ctx)
	if err != nil {
		log.Printf("[ERR] No se pudo leer contactos_monitoreados: %v\n", err)
		return
	}

	// Sincronizar títulos de temas existentes en Telegram (cambios de nombre de contacto, PushName o grupo)
	if h.notifier.HasProfileGroup() || h.notifier.HasStatusGroup() || h.notifier.HasMessagesGroup() {
		var renamedTopics int
		for i := range allTracked {
			if ctx.Err() != nil {
				return
			}
			var anyRenamed bool
			if h.notifier.HasProfileGroup() {
				renamed, syncErr := h.notifier.SyncProfileTopicTitle(ctx, &allTracked[i])
				if syncErr != nil {
					log.Printf("[PROFILE-WARN] No se pudo sincronizar nombre del tema de perfil de %s: %v\n", allTracked[i].ContactoKey, syncErr)
				} else if renamed {
					anyRenamed = true
				}
			}
			if h.notifier.HasStatusGroup() {
				renamed, syncErr := h.notifier.SyncStatusTopicTitle(ctx, &allTracked[i])
				if syncErr != nil {
					log.Printf("[PROFILE-WARN] No se pudo sincronizar nombre del tema de estado de %s: %v\n", allTracked[i].ContactoKey, syncErr)
				} else if renamed {
					anyRenamed = true
				}
			}
			if h.notifier.HasMessagesGroup() {
				renamed, syncErr := h.notifier.SyncMessagesContactTopicTitle(ctx, &allTracked[i])
				if syncErr != nil {
					log.Printf("[PROFILE-WARN] No se pudo sincronizar nombre del tema de mensajes de %s: %v\n", allTracked[i].ContactoKey, syncErr)
				} else if renamed {
					anyRenamed = true
				}
			}
			if anyRenamed {
				renamedTopics++
				if !sleepCtx(ctx, 450*time.Millisecond) {
					return
				}
			}
		}
		if h.notifier.HasMessagesGroup() {
			for grpJID, grpName := range activeGroupNames {
				if ctx.Err() != nil {
					return
				}
				renamed, syncErr := h.notifier.SyncMessagesGroupTopicTitle(ctx, grpJID, grpName)
				if syncErr != nil {
					log.Printf("[PROFILE-WARN] No se pudo sincronizar nombre del tema de grupo en Mensajes (%s): %v\n", grpJID, syncErr)
				} else if renamed {
					renamedTopics++
					if !sleepCtx(ctx, 450*time.Millisecond) {
						return
					}
				}
			}
		}
		if renamedTopics > 0 {
			log.Printf("[PROFILE] Se actualizaron %d nombres de temas en Telegram para reflejar contactos y grupos.\n", renamedTopics)
		}
	}

	log.Printf("[PROFILE] Revisando fotos de perfil de %d elementos (personas y grupos)...\n", len(allTracked))
	var updatedCount int

	for _, c := range allTracked {
		if ctx.Err() != nil || !h.client.IsConnected() {
			return
		}
		jid, parseErr := types.ParseJID(c.JID)
		if parseErr != nil || !isTrackableProfileJID(jid) {
			continue
		}

		itemCtx, itemCancel := context.WithTimeout(ctx, 90*time.Second)
		notified, checkErr := h.checkAndRecordProfilePicture(itemCtx, c.ContactoKey, jid, c.Nombre, c.Telefono, c.UltimaFotoID, c.UltimoSHA256, c.TieneFoto, "", "")
		if checkErr == nil && !notified && c.TieneFoto == 1 && c.UltimoTelegramMsgID == 0 && c.UltimaRutaFoto != "" && h.notifier.HasProfileGroup() {
			if stat, statErr := os.Stat(c.UltimaRutaFoto); statErr == nil && stat.Size() > 0 {
				backfillRec := &db.ProfilePicRecord{
					ContactoKey:    c.ContactoKey,
					JID:            c.JID,
					NombreContacto: c.Nombre,
					Telefono:       c.Telefono,
					Origen:         c.Origen,
					EsContacto:     c.EsContacto,
					Grupos:         c.Grupos,
					FotoID:         c.UltimaFotoID,
					Evento:         "inicial",
					RutaArchivo:    c.UltimaRutaFoto,
					SHA256:         c.UltimoSHA256,
					Timestamp:      c.ActualizadoEn,
				}
				if sendErr := h.notifier.SendProfilePictureEvent(itemCtx, backfillRec); sendErr != nil {
					log.Printf("[PROFILE-WARN] Error enviando foto pendiente de %s: %v\n", c.ContactoKey, sendErr)
				} else {
					notified = true
				}
			}
		}
		itemCancel()
		if checkErr != nil {
			log.Printf("[PROFILE-WARN] Error revisando foto de %s (%s): %v\n", c.Nombre, c.Telefono, checkErr)
		}
		if notified {
			updatedCount++
			if !sleepCtx(ctx, 800*time.Millisecond) {
				return
			}
		}

		if !sleepCtx(ctx, 1300*time.Millisecond) {
			return
		}
	}

	log.Printf("[PROFILE] Sincronización de fotos de perfil finalizada. Novedades notificadas: %d.\n", updatedCount)
}

func (h *Handler) checkAndRecordProfilePicture(
	ctx context.Context,
	contactKey string,
	jid types.JID,
	nombre, telefono, prevFotoID, prevSHA string,
	prevHasPic int,
	actorName, actorPhone string,
) (bool, error) {
	params := &whatsmeow.GetProfilePictureParams{
		Preview:    false,
		ExistingID: prevFotoID,
	}

	picInfo, err := h.client.GetProfilePictureInfo(ctx, jid, params)
	now := time.Now().Unix()

	if err != nil {
		if errors.Is(err, whatsmeow.ErrProfilePictureNotSet) {
			if prevHasPic == 1 {
				rec, changed, remErr := h.store.RecordProfilePicRemoved(ctx, contactKey, jid.String(), nombre, telefono, now)
				if remErr != nil {
					return false, remErr
				}
				if changed && rec != nil {
					rec.ActorName = actorName
					rec.ActorPhone = actorPhone
					log.Printf("[PROFILE-DEL] %s (%s) ya no tiene foto de perfil.\n", rec.NombreContacto, rec.Telefono)
					if sendErr := h.notifier.SendProfilePictureEvent(ctx, rec); sendErr != nil {
						return true, sendErr
					}
					return true, nil
				}
			} else {
				_ = h.store.TouchTrackedContactChecked(ctx, contactKey, now)
			}
			return false, nil
		}

		if errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized) {
			_ = h.store.TouchTrackedContactChecked(ctx, contactKey, now)
			return false, nil
		}

		return false, err
	}

	if picInfo == nil || (picInfo.ID != "" && picInfo.ID == prevFotoID) || picInfo.URL == "" {
		_ = h.store.TouchTrackedContactChecked(ctx, contactKey, now)
		return false, nil
	}

	data, ext, dlErr := h.downloadProfileImage(ctx, picInfo.URL)
	if dlErr != nil {
		return false, dlErr
	}

	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])

	if prevHasPic == 1 && prevSHA != "" && prevSHA == shaHex {
		_, _, _ = h.store.RecordProfilePicChange(ctx, contactKey, jid.String(), nombre, telefono, picInfo.ID, "", shaHex, now)
		return false, nil
	}

	safeKey := sanitizeID(contactKey)
	filename := fmt.Sprintf("%s_%d_%s%s", safeKey, now, shaHex[:10], ext)
	fullPath := filepath.Join(h.profileDir, filename)

	if err := os.WriteFile(fullPath, data, 0o640); err != nil {
		return false, fmt.Errorf("error guardando foto de perfil %s: %w", fullPath, err)
	}

	rec, changed, err := h.store.RecordProfilePicChange(ctx, contactKey, jid.String(), nombre, telefono, picInfo.ID, fullPath, shaHex, now)
	if err != nil {
		_ = os.Remove(fullPath)
		return false, err
	}
	if !changed || rec == nil {
		_ = os.Remove(fullPath)
		return false, nil
	}

	rec.ActorName = actorName
	rec.ActorPhone = actorPhone
	log.Printf("[PROFILE-%s] Foto guardada para %s (%s).\n", strings.ToUpper(rec.Evento), rec.NombreContacto, rec.Telefono)
	if err := h.notifier.SendProfilePictureEvent(ctx, rec); err != nil {
		return true, err
	}
	return true, nil
}

func (h *Handler) downloadProfileImage(ctx context.Context, imageURL string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := h.profileHTTP.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("HTTP %d descargando foto de perfil", resp.StatusCode)
	}

	const maxProfilePicBytes = 15 * 1024 * 1024
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxProfilePicBytes))
	if err != nil {
		return nil, "", err
	}
	if len(data) == 0 {
		return nil, "", fmt.Errorf("foto de perfil vacía")
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	ext := resolveExtension(contentType, ".jpg")
	if ext == ".jpeg" || ext == ".jpe" {
		ext = ".jpg"
	}
	return data, ext, nil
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
