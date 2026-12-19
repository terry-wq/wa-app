package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type MessageRecord struct {
	ID                string
	ChatID            string
	Remitente         string
	NombreContacto    string
	Telefono          string
	NombreChat        string
	EsGrupo           int
	EsViewOnce        int
	Tipo              string
	Contenido         string
	ContenidoOriginal string
	Editado           int
	RutaArchivo       string
	Timestamp         int64
	FechaLocal        string
	Eliminado         int
	TopicKey          string
	TopicTitle        string
}

type EditHistoryEntry struct {
	VersionNum   int
	TextoAnt     string
	TextoNuevo   string
	Timestamp    int64
	FechaLocal   string
}

type EditResult struct {
	Record       MessageRecord
	OriginalText string
	PreviousText string
	NewText      string
	EditNumber   int
	History      []EditHistoryEntry
}

type StatusRecord struct {
	ID              string
	RemitenteJID    string
	NombreContacto  string
	Telefono        string
	Tipo            string
	Contenido       string
	RutaArchivo     string
	Timestamp       int64
	FechaLocal      string
	Eliminado       int
	TelegramMsgID   int
	TelegramTopicID int
}

type TrackedContact struct {
	ContactoKey           string
	JID                   string
	Nombre                string
	Telefono              string
	Origen                string
	EsContacto            int
	Grupos                string
	UltimaFotoID          string
	TieneFoto             int
	UltimaRutaFoto        string
	UltimoSHA256          string
	UltimoTelegramMsgID   int
	UltimoTelegramTopicID int
	UltimaRevision        int64
	ActualizadoEn         int64
}

type TopicEntry struct {
	ContactoKey string
	ChatID      int64
	TopicID     int
	NombreTema  string
}

type ProfilePicRecord struct {
	IDRegistro              int64
	ContactoKey             string
	JID                     string
	NombreContacto          string
	Telefono                string
	Origen                  string
	EsContacto              int
	Grupos                  string
	FotoID                  string
	Evento                  string // "inicial", "cambio", "eliminada"
	RutaArchivo             string
	SHA256                  string
	TelegramMsgID           int
	TelegramTopicID         int
	Timestamp               int64
	FechaLocal              string
	PreviousRutaArchivo     string
	PreviousTelegramMsgID   int
	PreviousTelegramTopicID int
	ActorName               string
	ActorPhone              string
}

type Stats struct {
	TodayMessages       int64
	TotalMessages       int64
	TodayFiles          int64
	TotalFiles          int64
	TodayDeleted        int64
	TotalDeleted        int64
	TodayViewOnce       int64
	TotalViewOnce       int64
	TodayEdited         int64
	TotalEdited         int64
	TodayStatuses       int64
	TotalStatuses       int64
	TrackedContacts     int64
	TodayProfileChanges int64
	TotalProfileChanges int64
	MediaDiskBytes      int64
	MediaDiskFiles      int64
}

type Store struct {
	db *sql.DB
}

func BuildDSN(path string) string {
	return fmt.Sprintf(
		"file:%s?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)",
		filepath.ToSlash(path),
	)
}

func Open(dbPath string) (*Store, error) {
	conn, err := sql.Open("sqlite", BuildDSN(dbPath))
	if err != nil {
		return nil, fmt.Errorf("error abriendo SQLite: %w", err)
	}

	conn.SetMaxOpenConns(1)
	conn.SetMaxIdleConns(1)
	conn.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA busy_timeout=10000;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := conn.ExecContext(ctx, p); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("error ejecutando %q: %w", p, err)
		}
	}

	store := &Store{db: conn}
	if err := store.migrate(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}

	return store, nil
}

func (s *Store) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	const schema = `
	CREATE TABLE IF NOT EXISTS mensajes (
		id TEXT PRIMARY KEY,
		chat_id TEXT NOT NULL,
		remitente TEXT NOT NULL,
		nombre_contacto TEXT NOT NULL DEFAULT '',
		telefono TEXT NOT NULL DEFAULT '',
		nombre_chat TEXT NOT NULL DEFAULT '',
		es_grupo INTEGER NOT NULL DEFAULT 0,
		es_view_once INTEGER NOT NULL DEFAULT 0,
		tipo TEXT NOT NULL,
		contenido TEXT NOT NULL DEFAULT '',
		contenido_original TEXT NOT NULL DEFAULT '',
		editado INTEGER NOT NULL DEFAULT 0,
		ruta_archivo TEXT NOT NULL DEFAULT '',
		timestamp INTEGER NOT NULL,
		fecha_local TEXT NOT NULL DEFAULT '',
		eliminado INTEGER NOT NULL DEFAULT 0
	);

	CREATE INDEX IF NOT EXISTS idx_mensajes_timestamp ON mensajes(timestamp);
	CREATE INDEX IF NOT EXISTS idx_mensajes_eliminado ON mensajes(eliminado);
	CREATE INDEX IF NOT EXISTS idx_mensajes_chat_id ON mensajes(chat_id);

	CREATE TABLE IF NOT EXISTS mensaje_ediciones (
		id_edicion INTEGER PRIMARY KEY AUTOINCREMENT,
		mensaje_id TEXT NOT NULL,
		version_num INTEGER NOT NULL,
		texto_anterior TEXT NOT NULL,
		texto_nuevo TEXT NOT NULL,
		timestamp_edicion INTEGER NOT NULL,
		fecha_local_edicion TEXT NOT NULL DEFAULT ''
	);

	CREATE INDEX IF NOT EXISTS idx_ediciones_mensaje_id ON mensaje_ediciones(mensaje_id);

	CREATE TABLE IF NOT EXISTS estados (
		id TEXT PRIMARY KEY,
		remitente_jid TEXT NOT NULL,
		nombre_contacto TEXT NOT NULL DEFAULT '',
		telefono TEXT NOT NULL DEFAULT '',
		tipo TEXT NOT NULL,
		contenido TEXT NOT NULL DEFAULT '',
		ruta_archivo TEXT NOT NULL DEFAULT '',
		timestamp INTEGER NOT NULL,
		fecha_local TEXT NOT NULL DEFAULT '',
		eliminado INTEGER NOT NULL DEFAULT 0,
		telegram_msg_id INTEGER NOT NULL DEFAULT 0,
		telegram_topic_id INTEGER NOT NULL DEFAULT 0
	);

	CREATE INDEX IF NOT EXISTS idx_estados_timestamp ON estados(timestamp);
	CREATE INDEX IF NOT EXISTS idx_estados_remitente ON estados(remitente_jid);

	CREATE TABLE IF NOT EXISTS telegram_topics (
		contacto_key TEXT NOT NULL,
		chat_id INTEGER NOT NULL,
		topic_id INTEGER NOT NULL,
		nombre_tema TEXT NOT NULL DEFAULT '',
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (contacto_key, chat_id)
	);

	CREATE TABLE IF NOT EXISTS contactos_monitoreados (
		contacto_key TEXT PRIMARY KEY,
		jid TEXT NOT NULL,
		nombre TEXT NOT NULL DEFAULT '',
		telefono TEXT NOT NULL DEFAULT '',
		origen TEXT NOT NULL DEFAULT '',
		es_contacto INTEGER NOT NULL DEFAULT 0,
		grupos TEXT NOT NULL DEFAULT '',
		ultima_foto_id TEXT NOT NULL DEFAULT '',
		tiene_foto INTEGER NOT NULL DEFAULT 0,
		ultima_ruta_foto TEXT NOT NULL DEFAULT '',
		ultimo_sha256 TEXT NOT NULL DEFAULT '',
		ultimo_telegram_msg_id INTEGER NOT NULL DEFAULT 0,
		ultimo_telegram_topic_id INTEGER NOT NULL DEFAULT 0,
		ultima_revision INTEGER NOT NULL DEFAULT 0,
		actualizado_en INTEGER NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS grupos_wa (
		jid TEXT PRIMARY KEY,
		nombre TEXT NOT NULL DEFAULT '',
		actualizado_en INTEGER NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS grupo_miembros (
		grupo_jid TEXT NOT NULL,
		contacto_key TEXT NOT NULL,
		actualizado_en INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (grupo_jid, contacto_key)
	);

	CREATE INDEX IF NOT EXISTS idx_grupo_miembros_contacto ON grupo_miembros(contacto_key);

	CREATE TABLE IF NOT EXISTS fotos_perfil (
		id_registro INTEGER PRIMARY KEY AUTOINCREMENT,
		contacto_key TEXT NOT NULL,
		jid TEXT NOT NULL,
		nombre_contacto TEXT NOT NULL DEFAULT '',
		telefono TEXT NOT NULL DEFAULT '',
		foto_id TEXT NOT NULL DEFAULT '',
		evento TEXT NOT NULL,
		ruta_archivo TEXT NOT NULL DEFAULT '',
		sha256 TEXT NOT NULL DEFAULT '',
		telegram_msg_id INTEGER NOT NULL DEFAULT 0,
		telegram_topic_id INTEGER NOT NULL DEFAULT 0,
		timestamp INTEGER NOT NULL,
		fecha_local TEXT NOT NULL DEFAULT ''
	);

	CREATE INDEX IF NOT EXISTS idx_fotos_perfil_key ON fotos_perfil(contacto_key);
	CREATE INDEX IF NOT EXISTS idx_fotos_perfil_ts ON fotos_perfil(timestamp);
	`
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("error creando esquema en historial.db: %w", err)
	}

	extraCols := []struct {
		name string
		def  string
	}{
		{"nombre_contacto", "TEXT NOT NULL DEFAULT ''"},
		{"telefono", "TEXT NOT NULL DEFAULT ''"},
		{"nombre_chat", "TEXT NOT NULL DEFAULT ''"},
		{"es_grupo", "INTEGER NOT NULL DEFAULT 0"},
		{"es_view_once", "INTEGER NOT NULL DEFAULT 0"},
		{"fecha_local", "TEXT NOT NULL DEFAULT ''"},
		{"contenido_original", "TEXT NOT NULL DEFAULT ''"},
		{"editado", "INTEGER NOT NULL DEFAULT 0"},
	}

	existing, err := s.existingColumns(ctx, "mensajes")
	if err != nil {
		return err
	}
	for _, col := range extraCols {
		if !existing[col.name] {
			alter := fmt.Sprintf("ALTER TABLE mensajes ADD COLUMN %s %s;", col.name, col.def)
			if _, err := s.db.ExecContext(ctx, alter); err != nil {
				return fmt.Errorf("error migrando columna %s: %w", col.name, err)
			}
		}
	}

	statusExtraCols := []struct {
		name string
		def  string
	}{
		{"telegram_msg_id", "INTEGER NOT NULL DEFAULT 0"},
		{"telegram_topic_id", "INTEGER NOT NULL DEFAULT 0"},
	}

	existingStatusCols, err := s.existingColumns(ctx, "estados")
	if err != nil {
		return err
	}
	for _, col := range statusExtraCols {
		if !existingStatusCols[col.name] {
			alter := fmt.Sprintf("ALTER TABLE estados ADD COLUMN %s %s;", col.name, col.def)
			if _, err := s.db.ExecContext(ctx, alter); err != nil {
				return fmt.Errorf("error migrando columna estados.%s: %w", col.name, err)
			}
		}
	}

	trackedExtraCols := []struct {
		name string
		def  string
	}{
		{"es_contacto", "INTEGER NOT NULL DEFAULT 0"},
		{"grupos", "TEXT NOT NULL DEFAULT ''"},
	}

	existingTrackedCols, err := s.existingColumns(ctx, "contactos_monitoreados")
	if err != nil {
		return err
	}
	for _, col := range trackedExtraCols {
		if !existingTrackedCols[col.name] {
			alter := fmt.Sprintf("ALTER TABLE contactos_monitoreados ADD COLUMN %s %s;", col.name, col.def)
			if _, err := s.db.ExecContext(ctx, alter); err != nil {
				return fmt.Errorf("error migrando columna contactos_monitoreados.%s: %w", col.name, err)
			}
		}
	}

	return nil
}

func (s *Store) existingColumns(ctx context.Context, table string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s);", table))
	if err != nil {
		return nil, fmt.Errorf("error leyendo columnas de %s: %w", table, err)
	}
	defer func() {
		_ = rows.Close()
	}()

	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func (s *Store) SaveMessage(ctx context.Context, msg MessageRecord) error {
	if msg.FechaLocal == "" && msg.Timestamp > 0 {
		msg.FechaLocal = time.Unix(msg.Timestamp, 0).In(time.Local).Format("2006-01-02 15:04:05")
	}
	if msg.ContenidoOriginal == "" {
		msg.ContenidoOriginal = msg.Contenido
	}

	const query = `
	INSERT INTO mensajes (
		id, chat_id, remitente, nombre_contacto, telefono, nombre_chat,
		es_grupo, es_view_once, tipo, contenido, contenido_original, editado,
		ruta_archivo, timestamp, fecha_local, eliminado
	)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		nombre_contacto = CASE WHEN excluded.nombre_contacto != '' THEN excluded.nombre_contacto ELSE mensajes.nombre_contacto END,
		telefono = CASE WHEN excluded.telefono != '' THEN excluded.telefono ELSE mensajes.telefono END,
		nombre_chat = CASE WHEN excluded.nombre_chat != '' THEN excluded.nombre_chat ELSE mensajes.nombre_chat END,
		fecha_local = CASE WHEN excluded.fecha_local != '' THEN excluded.fecha_local ELSE mensajes.fecha_local END,
		contenido = CASE WHEN excluded.contenido != '' THEN excluded.contenido ELSE mensajes.contenido END,
		ruta_archivo = CASE WHEN excluded.ruta_archivo != '' THEN excluded.ruta_archivo ELSE mensajes.ruta_archivo END;
	`
	_, err := s.db.ExecContext(
		ctx,
		query,
		msg.ID,
		msg.ChatID,
		msg.Remitente,
		msg.NombreContacto,
		msg.Telefono,
		msg.NombreChat,
		msg.EsGrupo,
		msg.EsViewOnce,
		msg.Tipo,
		msg.Contenido,
		msg.ContenidoOriginal,
		msg.Editado,
		msg.RutaArchivo,
		msg.Timestamp,
		msg.FechaLocal,
		msg.Eliminado,
	)
	if err != nil {
		return fmt.Errorf("error guardando mensaje %s: %w", msg.ID, err)
	}
	return nil
}

// RecordMessageEdit registra una edición conservando el texto original y toda la cadena de ediciones.
// Devuelve found=false si el mensaje original no existía en SQLite; found=true y res=nil si no hubo cambio de texto.
func (s *Store) RecordMessageEdit(ctx context.Context, msgID, newContent string, editTS int64) (*EditResult, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("error iniciando transacción de edición: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	const selectQuery = `
	SELECT id, chat_id, remitente, nombre_contacto, telefono, nombre_chat,
	       es_grupo, es_view_once, tipo, contenido, contenido_original, editado,
	       ruta_archivo, timestamp, fecha_local, eliminado
	FROM mensajes
	WHERE id = ?
	LIMIT 1;
	`
	var rec MessageRecord
	err = tx.QueryRowContext(ctx, selectQuery, msgID).Scan(
		&rec.ID,
		&rec.ChatID,
		&rec.Remitente,
		&rec.NombreContacto,
		&rec.Telefono,
		&rec.NombreChat,
		&rec.EsGrupo,
		&rec.EsViewOnce,
		&rec.Tipo,
		&rec.Contenido,
		&rec.ContenidoOriginal,
		&rec.Editado,
		&rec.RutaArchivo,
		&rec.Timestamp,
		&rec.FechaLocal,
		&rec.Eliminado,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("error consultando mensaje original %s: %w", msgID, err)
	}

	prevText := rec.Contenido
	if prevText == newContent {
		return nil, true, nil
	}

	origText := rec.ContenidoOriginal
	if origText == "" {
		origText = prevText
	}

	newEditCount := rec.Editado + 1
	if editTS <= 0 {
		editTS = time.Now().Unix()
	}
	editFechaLocal := time.Unix(editTS, 0).In(time.Local).Format("2006-01-02 15:04:05")

	const updateMsg = `
	UPDATE mensajes
	SET contenido = ?,
	    contenido_original = ?,
	    editado = ?
	WHERE id = ?;
	`
	if _, err := tx.ExecContext(ctx, updateMsg, newContent, origText, newEditCount, msgID); err != nil {
		return nil, true, fmt.Errorf("error actualizando mensaje editado %s: %w", msgID, err)
	}

	const insertHist = `
	INSERT INTO mensaje_ediciones (mensaje_id, version_num, texto_anterior, texto_nuevo, timestamp_edicion, fecha_local_edicion)
	VALUES (?, ?, ?, ?, ?, ?);
	`
	if _, err := tx.ExecContext(ctx, insertHist, msgID, newEditCount, prevText, newContent, editTS, editFechaLocal); err != nil {
		return nil, true, fmt.Errorf("error guardando historial de edición %s: %w", msgID, err)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT version_num, texto_anterior, texto_nuevo, timestamp_edicion, fecha_local_edicion
		FROM mensaje_ediciones
		WHERE mensaje_id = ?
		ORDER BY version_num ASC;
	`, msgID)
	if err != nil {
		return nil, true, fmt.Errorf("error leyendo historial de ediciones %s: %w", msgID, err)
	}

	var history []EditHistoryEntry
	for rows.Next() {
		var h EditHistoryEntry
		if err := rows.Scan(&h.VersionNum, &h.TextoAnt, &h.TextoNuevo, &h.Timestamp, &h.FechaLocal); err != nil {
			_ = rows.Close()
			return nil, true, err
		}
		history = append(history, h)
	}
	if err := rows.Close(); err != nil {
		return nil, true, err
	}

	if err := tx.Commit(); err != nil {
		return nil, true, fmt.Errorf("error haciendo commit de edición %s: %w", msgID, err)
	}

	rec.Contenido = newContent
	rec.ContenidoOriginal = origText
	rec.Editado = newEditCount

	return &EditResult{
		Record:       rec,
		OriginalText: origText,
		PreviousText: prevText,
		NewText:      newContent,
		EditNumber:   newEditCount,
		History:      history,
	}, true, nil
}

// MarkAsDeleted marca eliminado=1 sin borrar registro ni archivo.
func (s *Store) MarkAsDeleted(ctx context.Context, id string) (*MessageRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("error iniciando transacción: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	const selectQuery = `
	SELECT id, chat_id, remitente, nombre_contacto, telefono, nombre_chat,
	       es_grupo, es_view_once, tipo, contenido, contenido_original, editado,
	       ruta_archivo, timestamp, fecha_local, eliminado
	FROM mensajes
	WHERE id = ?
	LIMIT 1;
	`
	var rec MessageRecord
	err = tx.QueryRowContext(ctx, selectQuery, id).Scan(
		&rec.ID,
		&rec.ChatID,
		&rec.Remitente,
		&rec.NombreContacto,
		&rec.Telefono,
		&rec.NombreChat,
		&rec.EsGrupo,
		&rec.EsViewOnce,
		&rec.Tipo,
		&rec.Contenido,
		&rec.ContenidoOriginal,
		&rec.Editado,
		&rec.RutaArchivo,
		&rec.Timestamp,
		&rec.FechaLocal,
		&rec.Eliminado,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("error consultando mensaje %s: %w", id, err)
	}

	if rec.Eliminado == 1 {
		return nil, nil
	}

	if _, err := tx.ExecContext(ctx, `UPDATE mensajes SET eliminado = 1 WHERE id = ?;`, id); err != nil {
		return nil, fmt.Errorf("error actualizando eliminado=1 para %s: %w", id, err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("error haciendo commit de revocación %s: %w", id, err)
	}

	rec.Eliminado = 1
	return &rec, nil
}

// SaveStatus guarda un estado de WhatsApp. Devuelve true si es nuevo (o no existía previamente).
func (s *Store) SaveStatus(ctx context.Context, st StatusRecord) (bool, error) {
	if st.FechaLocal == "" && st.Timestamp > 0 {
		st.FechaLocal = time.Unix(st.Timestamp, 0).In(time.Local).Format("2006-01-02 15:04:05")
	}

	const query = `
	INSERT OR IGNORE INTO estados (
		id, remitente_jid, nombre_contacto, telefono, tipo, contenido, ruta_archivo, timestamp, fecha_local, eliminado
	)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`
	res, err := s.db.ExecContext(
		ctx,
		query,
		st.ID,
		st.RemitenteJID,
		st.NombreContacto,
		st.Telefono,
		st.Tipo,
		st.Contenido,
		st.RutaArchivo,
		st.Timestamp,
		st.FechaLocal,
		st.Eliminado,
	)
	if err != nil {
		return false, fmt.Errorf("error guardando estado %s: %w", st.ID, err)
	}
	affected, _ := res.RowsAffected()
	return affected > 0, nil
}

func (s *Store) UpdateStatusTelegramMsg(ctx context.Context, id string, topicID, msgID int) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE estados SET telegram_topic_id = ?, telegram_msg_id = ? WHERE id = ?;
	`, topicID, msgID, id)
	return err
}

func (s *Store) MarkStatusAsDeleted(ctx context.Context, id string) (*StatusRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var st StatusRecord
	err = tx.QueryRowContext(ctx, `
		SELECT id, remitente_jid, nombre_contacto, telefono, tipo, contenido, ruta_archivo,
		       timestamp, fecha_local, eliminado, telegram_msg_id, telegram_topic_id
		FROM estados WHERE id = ? LIMIT 1;
	`, id).Scan(
		&st.ID, &st.RemitenteJID, &st.NombreContacto, &st.Telefono,
		&st.Tipo, &st.Contenido, &st.RutaArchivo, &st.Timestamp, &st.FechaLocal,
		&st.Eliminado, &st.TelegramMsgID, &st.TelegramTopicID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if st.Eliminado == 1 {
		return nil, nil
	}

	if _, err := tx.ExecContext(ctx, `UPDATE estados SET eliminado = 1 WHERE id = ?;`, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	st.Eliminado = 1
	return &st, nil
}

func (s *Store) GetTopicID(ctx context.Context, contactKey string, chatID int64) (int, error) {
	var topicID int
	err := s.db.QueryRowContext(ctx, `
		SELECT topic_id FROM telegram_topics WHERE contacto_key = ? AND chat_id = ? LIMIT 1;
	`, contactKey, chatID).Scan(&topicID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return topicID, nil
}

func (s *Store) GetTopicEntry(ctx context.Context, contactKey string, chatID int64) (*TopicEntry, error) {
	var t TopicEntry
	err := s.db.QueryRowContext(ctx, `
		SELECT contacto_key, chat_id, topic_id, nombre_tema
		FROM telegram_topics
		WHERE contacto_key = ? AND chat_id = ?
		LIMIT 1;
	`, contactKey, chatID).Scan(&t.ContactoKey, &t.ChatID, &t.TopicID, &t.NombreTema)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *Store) ListTopicsForChat(ctx context.Context, chatID int64) ([]TopicEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT contacto_key, chat_id, topic_id, nombre_tema
		FROM telegram_topics
		WHERE chat_id = ?;
	`, chatID)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []TopicEntry
	for rows.Next() {
		var t TopicEntry
		if err := rows.Scan(&t.ContactoKey, &t.ChatID, &t.TopicID, &t.NombreTema); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) SaveTopicID(ctx context.Context, contactKey string, chatID int64, topicID int, topicName string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO telegram_topics (contacto_key, chat_id, topic_id, nombre_tema, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(contacto_key, chat_id) DO UPDATE SET
			topic_id = excluded.topic_id,
			nombre_tema = excluded.nombre_tema,
			updated_at = excluded.updated_at;
	`, contactKey, chatID, topicID, topicName, time.Now().Unix())
	return err
}

func (s *Store) DeleteTopicID(ctx context.Context, contactKey string, chatID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM telegram_topics WHERE contacto_key = ? AND chat_id = ?;`, contactKey, chatID)
	return err
}

func (s *Store) UpsertGroupInfo(ctx context.Context, groupJID, groupName string) (prevName string, changed bool, err error) {
	groupJID = strings.TrimSpace(groupJID)
	groupName = strings.TrimSpace(groupName)
	if groupJID == "" {
		return "", false, nil
	}

	err = s.db.QueryRowContext(ctx, `SELECT nombre FROM grupos_wa WHERE jid = ? LIMIT 1;`, groupJID).Scan(&prevName)
	exists := true
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
		prevName = ""
	} else if err != nil {
		return "", false, err
	}

	now := time.Now().Unix()
	if !exists {
		_, err = s.db.ExecContext(ctx, `
			INSERT INTO grupos_wa (jid, nombre, actualizado_en) VALUES (?, ?, ?);
		`, groupJID, groupName, now)
		return "", false, err
	}

	if groupName != "" && prevName != "" && prevName != groupName {
		changed = true
	}

	_, err = s.db.ExecContext(ctx, `
		UPDATE grupos_wa
		SET nombre = CASE WHEN ? != '' THEN ? ELSE nombre END,
		    actualizado_en = ?
		WHERE jid = ?;
	`, groupName, groupName, now, groupJID)
	return prevName, changed, err
}

func (s *Store) SetGroupMembers(ctx context.Context, groupJID string, memberKeys []string) error {
	groupJID = strings.TrimSpace(groupJID)
	if groupJID == "" {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if _, err := tx.ExecContext(ctx, `DELETE FROM grupo_miembros WHERE grupo_jid = ?;`, groupJID); err != nil {
		return err
	}

	now := time.Now().Unix()
	seen := make(map[string]bool, len(memberKeys))
	for _, k := range memberKeys {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO grupo_miembros (grupo_jid, contacto_key, actualizado_en)
			VALUES (?, ?, ?);
		`, groupJID, k, now); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (s *Store) AddGroupMember(ctx context.Context, groupJID, contactoKey string) error {
	groupJID = strings.TrimSpace(groupJID)
	contactoKey = strings.TrimSpace(contactoKey)
	if groupJID == "" || contactoKey == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO grupo_miembros (grupo_jid, contacto_key, actualizado_en)
		VALUES (?, ?, ?)
		ON CONFLICT(grupo_jid, contacto_key) DO UPDATE SET actualizado_en = excluded.actualizado_en;
	`, groupJID, contactoKey, time.Now().Unix())
	return err
}

func (s *Store) GetContactGroupNames(ctx context.Context, contactoKey string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT g.nombre
		FROM grupo_miembros gm
		JOIN grupos_wa g ON g.jid = gm.grupo_jid
		WHERE gm.contacto_key = ? AND TRIM(g.nombre) != ''
		ORDER BY LOWER(g.nombre) ASC;
	`, contactoKey)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func (s *Store) RefreshContactGroupsColumn(ctx context.Context, contactoKey string) (string, error) {
	names, err := s.GetContactGroupNames(ctx, contactoKey)
	if err != nil {
		return "", err
	}
	joined := strings.Join(names, ", ")
	_, err = s.db.ExecContext(ctx, `
		UPDATE contactos_monitoreados SET grupos = ? WHERE contacto_key = ?;
	`, joined, contactoKey)
	return joined, err
}

func (s *Store) PruneInactiveGroups(ctx context.Context, activeGroupJIDs []string) error {
	activeSet := make(map[string]bool, len(activeGroupJIDs))
	for _, id := range activeGroupJIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			activeSet[trimmed] = true
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	rows, err := tx.QueryContext(ctx, `SELECT jid FROM grupos_wa;`)
	if err != nil {
		return err
	}
	var staleGroups []string
	for rows.Next() {
		var jid string
		if scanErr := rows.Scan(&jid); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if !activeSet[jid] {
			staleGroups = append(staleGroups, jid)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}

	// También detectar posibles filas huérfanas en grupo_miembros cuyo grupo no esté activo
	mRows, err := tx.QueryContext(ctx, `SELECT DISTINCT grupo_jid FROM grupo_miembros;`)
	if err != nil {
		return err
	}
	staleSeen := make(map[string]bool, len(staleGroups))
	for _, g := range staleGroups {
		staleSeen[g] = true
	}
	for mRows.Next() {
		var jid string
		if scanErr := mRows.Scan(&jid); scanErr != nil {
			_ = mRows.Close()
			return scanErr
		}
		if !activeSet[jid] && !staleSeen[jid] {
			staleSeen[jid] = true
			staleGroups = append(staleGroups, jid)
		}
	}
	if err := mRows.Close(); err != nil {
		return err
	}

	for _, g := range staleGroups {
		if _, err := tx.ExecContext(ctx, `DELETE FROM grupo_miembros WHERE grupo_jid = ?;`, g); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM grupos_wa WHERE jid = ?;`, g); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM contactos_monitoreados WHERE contacto_key = ?;`, "grp:"+g); err != nil {
			return err
		}
	}

	if err := pruneOrphanedGroupContactsTx(ctx, tx); err != nil {
		return err
	}

	return tx.Commit()
}

func (s *Store) RemoveGroup(ctx context.Context, groupJID string) error {
	groupJID = strings.TrimSpace(groupJID)
	if groupJID == "" {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if _, err := tx.ExecContext(ctx, `DELETE FROM grupo_miembros WHERE grupo_jid = ?;`, groupJID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM grupos_wa WHERE jid = ?;`, groupJID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM contactos_monitoreados WHERE contacto_key = ?;`, "grp:"+groupJID); err != nil {
		return err
	}
	if err := pruneOrphanedGroupContactsTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetGroupName(ctx context.Context, groupJID string) (string, error) {
	groupJID = strings.TrimSpace(groupJID)
	if groupJID == "" {
		return "", nil
	}
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT nombre FROM grupos_wa WHERE jid = ? LIMIT 1;`, groupJID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return strings.TrimSpace(name), err
}

func (s *Store) RemoveGroupMember(ctx context.Context, groupJID, contactoKey string) (bool, *TrackedContact, error) {
	groupJID = strings.TrimSpace(groupJID)
	contactoKey = strings.TrimSpace(contactoKey)
	if groupJID == "" || contactoKey == "" {
		return false, nil, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if _, err := tx.ExecContext(ctx, `DELETE FROM grupo_miembros WHERE grupo_jid = ? AND contacto_key = ?;`, groupJID, contactoKey); err != nil {
		return false, nil, err
	}
	if err := pruneOrphanedGroupContactsTx(ctx, tx); err != nil {
		return false, nil, err
	}
	if err := tx.Commit(); err != nil {
		return false, nil, err
	}

	updated, err := s.GetTrackedContact(ctx, contactoKey)
	if err != nil {
		return false, nil, err
	}
	return updated != nil, updated, nil
}

func pruneOrphanedGroupContactsTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE contactos_monitoreados SET grupos = '';`); err != nil {
		return err
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT gm.contacto_key, g.nombre
		FROM grupo_miembros gm
		JOIN grupos_wa g ON g.jid = gm.grupo_jid
		WHERE TRIM(g.nombre) != ''
		ORDER BY gm.contacto_key ASC, LOWER(g.nombre) ASC;
	`)
	if err != nil {
		return err
	}
	groupMap := make(map[string][]string)
	for rows.Next() {
		var key, name string
		if scanErr := rows.Scan(&key, &name); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		groupMap[key] = append(groupMap[key], name)
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for key, names := range groupMap {
		if _, err := tx.ExecContext(ctx, `UPDATE contactos_monitoreados SET grupos = ? WHERE contacto_key = ?;`, strings.Join(names, ", "), key); err != nil {
			return err
		}
	}

	_, err = tx.ExecContext(ctx, `
		DELETE FROM contactos_monitoreados
		WHERE es_contacto = 0
		  AND origen IN ('grupo', 'perfil_cache', 'contacto', 'conversacion')
		  AND NOT EXISTS (
			  SELECT 1 FROM grupo_miembros gm
			  WHERE gm.contacto_key = contactos_monitoreados.contacto_key
		  )
		  AND NOT EXISTS (
			  SELECT 1 FROM mensajes m
			  WHERE m.chat_id NOT LIKE '%@g.us'
			    AND (
					m.chat_id = contactos_monitoreados.jid
					OR (contactos_monitoreados.telefono != '' AND m.chat_id = contactos_monitoreados.telefono || '@s.whatsapp.net')
				)
		  )
		  AND NOT EXISTS (
			  SELECT 1 FROM estados e
			  WHERE e.remitente_jid = contactos_monitoreados.jid
			     OR (contactos_monitoreados.telefono != '' AND e.telefono = contactos_monitoreados.telefono)
		  );
	`)
	return err
}

func (s *Store) ListGroupMemberContacts(ctx context.Context, groupJID string) ([]TrackedContact, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.contacto_key, c.jid, c.nombre, c.telefono, c.origen, c.es_contacto, c.grupos,
		       c.ultima_foto_id, c.tiene_foto, c.ultima_ruta_foto, c.ultimo_sha256,
		       c.ultimo_telegram_msg_id, c.ultimo_telegram_topic_id, c.ultima_revision, c.actualizado_en
		FROM grupo_miembros gm
		JOIN contactos_monitoreados c ON c.contacto_key = gm.contacto_key
		WHERE gm.grupo_jid = ?;
	`, groupJID)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []TrackedContact
	for rows.Next() {
		var c TrackedContact
		if err := rows.Scan(
			&c.ContactoKey, &c.JID, &c.Nombre, &c.Telefono, &c.Origen, &c.EsContacto, &c.Grupos,
			&c.UltimaFotoID, &c.TieneFoto, &c.UltimaRutaFoto, &c.UltimoSHA256,
			&c.UltimoTelegramMsgID, &c.UltimoTelegramTopicID, &c.UltimaRevision, &c.ActualizadoEn,
		); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) UpsertTrackedContact(ctx context.Context, c TrackedContact) error {
	if c.ContactoKey == "" {
		return nil
	}
	now := time.Now().Unix()
	if c.ActualizadoEn <= 0 {
		c.ActualizadoEn = now
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO contactos_monitoreados (
			contacto_key, jid, nombre, telefono, origen, es_contacto, grupos, actualizado_en
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(contacto_key) DO UPDATE SET
			jid = CASE WHEN excluded.jid != '' THEN excluded.jid ELSE contactos_monitoreados.jid END,
			nombre = CASE
				WHEN excluded.nombre != '' AND excluded.nombre != 'Contacto desconocido' AND (
					excluded.es_contacto = 1 OR
					excluded.origen = 'grupo_perfil' OR
					(contactos_monitoreados.es_contacto = 0 AND excluded.nombre NOT LIKE '+%') OR
					contactos_monitoreados.nombre = '' OR
					contactos_monitoreados.nombre = 'Contacto desconocido' OR
					contactos_monitoreados.nombre LIKE '+%'
				) THEN excluded.nombre
				ELSE contactos_monitoreados.nombre
			END,
			telefono = CASE WHEN excluded.telefono != '' THEN excluded.telefono ELSE contactos_monitoreados.telefono END,
			es_contacto = CASE WHEN excluded.es_contacto = 1 THEN 1 ELSE contactos_monitoreados.es_contacto END,
			origen = CASE
				WHEN excluded.es_contacto = 1 THEN 'contacto'
				WHEN contactos_monitoreados.es_contacto = 0 AND contactos_monitoreados.origen = 'contacto' AND excluded.origen != '' THEN excluded.origen
				WHEN contactos_monitoreados.origen = '' OR contactos_monitoreados.origen = 'evento_vivo' THEN excluded.origen
				WHEN excluded.origen IN ('chat', 'chat_historial') AND contactos_monitoreados.origen IN ('grupo', 'estado', 'conversacion') THEN excluded.origen
				ELSE contactos_monitoreados.origen
			END,
			grupos = CASE WHEN excluded.grupos != '' THEN excluded.grupos ELSE contactos_monitoreados.grupos END,
			actualizado_en = excluded.actualizado_en;
	`, c.ContactoKey, c.JID, c.Nombre, c.Telefono, c.Origen, c.EsContacto, c.Grupos, c.ActualizadoEn)
	return err
}

func (s *Store) UpdateContactSavedStatus(ctx context.Context, contactoKey, nombre, origen string, esContacto int) error {
	if contactoKey == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE contactos_monitoreados
		SET es_contacto = ?,
		    nombre = CASE WHEN ? != '' THEN ? ELSE nombre END,
		    origen = CASE WHEN ? != '' THEN ? ELSE origen END,
		    actualizado_en = ?
		WHERE contacto_key = ?;
	`, esContacto, nombre, nombre, origen, origen, time.Now().Unix(), contactoKey)
	return err
}

func (s *Store) GetTrackedContact(ctx context.Context, contactoKey string) (*TrackedContact, error) {
	var c TrackedContact
	err := s.db.QueryRowContext(ctx, `
		SELECT contacto_key, jid, nombre, telefono, origen, es_contacto, grupos, ultima_foto_id, tiene_foto,
		       ultima_ruta_foto, ultimo_sha256, ultimo_telegram_msg_id, ultimo_telegram_topic_id,
		       ultima_revision, actualizado_en
		FROM contactos_monitoreados WHERE contacto_key = ? LIMIT 1;
	`, contactoKey).Scan(
		&c.ContactoKey, &c.JID, &c.Nombre, &c.Telefono, &c.Origen, &c.EsContacto, &c.Grupos,
		&c.UltimaFotoID, &c.TieneFoto, &c.UltimaRutaFoto, &c.UltimoSHA256,
		&c.UltimoTelegramMsgID, &c.UltimoTelegramTopicID, &c.UltimaRevision, &c.ActualizadoEn,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if names, err := s.GetContactGroupNames(ctx, c.ContactoKey); err == nil && len(names) > 0 {
		c.Grupos = strings.Join(names, ", ")
	}
	return &c, nil
}

func (s *Store) ListTrackedContacts(ctx context.Context) ([]TrackedContact, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT contacto_key, jid, nombre, telefono, origen, es_contacto, grupos, ultima_foto_id, tiene_foto,
		       ultima_ruta_foto, ultimo_sha256, ultimo_telegram_msg_id, ultimo_telegram_topic_id,
		       ultima_revision, actualizado_en
		FROM contactos_monitoreados
		ORDER BY ultima_revision ASC, actualizado_en DESC;
	`)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var out []TrackedContact
	for rows.Next() {
		var c TrackedContact
		if err := rows.Scan(
			&c.ContactoKey, &c.JID, &c.Nombre, &c.Telefono, &c.Origen, &c.EsContacto, &c.Grupos,
			&c.UltimaFotoID, &c.TieneFoto, &c.UltimaRutaFoto, &c.UltimoSHA256,
			&c.UltimoTelegramMsgID, &c.UltimoTelegramTopicID, &c.UltimaRevision, &c.ActualizadoEn,
		); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if names, gErr := s.GetContactGroupNames(ctx, out[i].ContactoKey); gErr == nil && len(names) > 0 {
			out[i].Grupos = strings.Join(names, ", ")
		}
	}
	return out, nil
}

func (s *Store) ListMessageChatJIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT chat_id FROM mensajes WHERE chat_id != '';`)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = rows.Close()
	}()

	var jids []string
	for rows.Next() {
		var jid string
		if err := rows.Scan(&jid); err != nil {
			return nil, err
		}
		jids = append(jids, jid)
	}
	return jids, rows.Err()
}

func (s *Store) TouchTrackedContactChecked(ctx context.Context, contactoKey string, ts int64) error {
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE contactos_monitoreados SET ultima_revision = ? WHERE contacto_key = ?;
	`, ts, contactoKey)
	return err
}

func (s *Store) RecordProfilePicChange(ctx context.Context, contactoKey, jid, nombre, telefono, fotoID, rutaArchivo, sha256 string, ts int64) (*ProfilePicRecord, bool, error) {
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	fechaLocal := time.Unix(ts, 0).In(time.Local).Format("2006-01-02 15:04:05")

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var cur TrackedContact
	var exists bool
	err = tx.QueryRowContext(ctx, `
		SELECT contacto_key, jid, nombre, telefono, origen, es_contacto, grupos, ultima_foto_id, tiene_foto,
		       ultima_ruta_foto, ultimo_sha256, ultimo_telegram_msg_id, ultimo_telegram_topic_id
		FROM contactos_monitoreados WHERE contacto_key = ? LIMIT 1;
	`, contactoKey).Scan(
		&cur.ContactoKey, &cur.JID, &cur.Nombre, &cur.Telefono, &cur.Origen, &cur.EsContacto, &cur.Grupos,
		&cur.UltimaFotoID, &cur.TieneFoto, &cur.UltimaRutaFoto, &cur.UltimoSHA256,
		&cur.UltimoTelegramMsgID, &cur.UltimoTelegramTopicID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
	} else if err != nil {
		return nil, false, err
	} else {
		exists = true
	}

	if exists {
		if cur.TieneFoto == 1 && fotoID != "" && cur.UltimaFotoID == fotoID {
			_, _ = tx.ExecContext(ctx, `UPDATE contactos_monitoreados SET ultima_revision = ? WHERE contacto_key = ?;`, ts, contactoKey)
			_ = tx.Commit()
			return nil, false, nil
		}
		if cur.TieneFoto == 1 && sha256 != "" && cur.UltimoSHA256 == sha256 {
			_, _ = tx.ExecContext(ctx, `
				UPDATE contactos_monitoreados
				SET ultima_foto_id = CASE WHEN ? != '' THEN ? ELSE ultima_foto_id END,
				    ultima_revision = ?
				WHERE contacto_key = ?;
			`, fotoID, fotoID, ts, contactoKey)
			_ = tx.Commit()
			return nil, false, nil
		}
	}

	var histCount int
	_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM fotos_perfil WHERE contacto_key = ?;`, contactoKey).Scan(&histCount)

	evento := "cambio"
	if histCount == 0 && (!exists || cur.TieneFoto == 0) {
		evento = "inicial"
	}

	origen := cur.Origen
	if origen == "" {
		origen = "perfil"
	}
	esContacto := cur.EsContacto
	grupos := cur.Grupos

	if exists {
		if nombre == "" {
			nombre = cur.Nombre
		}
		if telefono == "" {
			telefono = cur.Telefono
		}
		if jid == "" {
			jid = cur.JID
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO contactos_monitoreados (
			contacto_key, jid, nombre, telefono, origen, es_contacto, grupos, ultima_foto_id, tiene_foto,
			ultima_ruta_foto, ultimo_sha256, ultima_revision, actualizado_en
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
		ON CONFLICT(contacto_key) DO UPDATE SET
			jid = CASE WHEN excluded.jid != '' THEN excluded.jid ELSE contactos_monitoreados.jid END,
			nombre = CASE WHEN excluded.nombre != '' THEN excluded.nombre ELSE contactos_monitoreados.nombre END,
			telefono = CASE WHEN excluded.telefono != '' THEN excluded.telefono ELSE contactos_monitoreados.telefono END,
			ultima_foto_id = excluded.ultima_foto_id,
			tiene_foto = 1,
			ultima_ruta_foto = excluded.ultima_ruta_foto,
			ultimo_sha256 = excluded.ultimo_sha256,
			ultima_revision = excluded.ultima_revision,
			actualizado_en = excluded.actualizado_en;
	`, contactoKey, jid, nombre, telefono, origen, esContacto, grupos, fotoID, rutaArchivo, sha256, ts, ts); err != nil {
		return nil, false, err
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO fotos_perfil (
			contacto_key, jid, nombre_contacto, telefono, foto_id, evento,
			ruta_archivo, sha256, timestamp, fecha_local
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`, contactoKey, jid, nombre, telefono, fotoID, evento, rutaArchivo, sha256, ts, fechaLocal)
	if err != nil {
		return nil, false, err
	}
	regID, _ := res.LastInsertId()

	if err := tx.Commit(); err != nil {
		return nil, false, err
	}

	if gNames, gErr := s.GetContactGroupNames(ctx, contactoKey); gErr == nil && len(gNames) > 0 {
		grupos = strings.Join(gNames, ", ")
	}

	return &ProfilePicRecord{
		IDRegistro:              regID,
		ContactoKey:             contactoKey,
		JID:                     jid,
		NombreContacto:          nombre,
		Telefono:                telefono,
		Origen:                  origen,
		EsContacto:              esContacto,
		Grupos:                  grupos,
		FotoID:                  fotoID,
		Evento:                  evento,
		RutaArchivo:             rutaArchivo,
		SHA256:                  sha256,
		Timestamp:               ts,
		FechaLocal:              fechaLocal,
		PreviousRutaArchivo:     cur.UltimaRutaFoto,
		PreviousTelegramMsgID:   cur.UltimoTelegramMsgID,
		PreviousTelegramTopicID: cur.UltimoTelegramTopicID,
	}, true, nil
}

func (s *Store) RecordProfilePicRemoved(ctx context.Context, contactoKey, jid, nombre, telefono string, ts int64) (*ProfilePicRecord, bool, error) {
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	fechaLocal := time.Unix(ts, 0).In(time.Local).Format("2006-01-02 15:04:05")

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var cur TrackedContact
	err = tx.QueryRowContext(ctx, `
		SELECT contacto_key, jid, nombre, telefono, origen, es_contacto, grupos, ultima_foto_id, tiene_foto,
		       ultima_ruta_foto, ultimo_telegram_msg_id, ultimo_telegram_topic_id
		FROM contactos_monitoreados WHERE contacto_key = ? LIMIT 1;
	`, contactoKey).Scan(
		&cur.ContactoKey, &cur.JID, &cur.Nombre, &cur.Telefono, &cur.Origen, &cur.EsContacto, &cur.Grupos,
		&cur.UltimaFotoID, &cur.TieneFoto, &cur.UltimaRutaFoto,
		&cur.UltimoTelegramMsgID, &cur.UltimoTelegramTopicID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	if cur.TieneFoto == 0 {
		_, _ = tx.ExecContext(ctx, `UPDATE contactos_monitoreados SET ultima_revision = ? WHERE contacto_key = ?;`, ts, contactoKey)
		_ = tx.Commit()
		return nil, false, nil
	}

	if nombre == "" {
		nombre = cur.Nombre
	}
	if telefono == "" {
		telefono = cur.Telefono
	}
	if jid == "" {
		jid = cur.JID
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE contactos_monitoreados
		SET tiene_foto = 0,
		    ultima_foto_id = '',
		    ultimo_sha256 = '',
		    ultima_revision = ?,
		    actualizado_en = ?,
		    nombre = CASE WHEN ? != '' THEN ? ELSE nombre END,
		    telefono = CASE WHEN ? != '' THEN ? ELSE telefono END
		WHERE contacto_key = ?;
	`, ts, ts, nombre, nombre, telefono, telefono, contactoKey); err != nil {
		return nil, false, err
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO fotos_perfil (
			contacto_key, jid, nombre_contacto, telefono, foto_id, evento,
			ruta_archivo, sha256, timestamp, fecha_local
		)
		VALUES (?, ?, ?, ?, '', 'eliminada', ?, '', ?, ?);
	`, contactoKey, jid, nombre, telefono, cur.UltimaRutaFoto, ts, fechaLocal)
	if err != nil {
		return nil, false, err
	}
	regID, _ := res.LastInsertId()

	if err := tx.Commit(); err != nil {
		return nil, false, err
	}

	grupos := cur.Grupos
	if gNames, gErr := s.GetContactGroupNames(ctx, contactoKey); gErr == nil && len(gNames) > 0 {
		grupos = strings.Join(gNames, ", ")
	}

	return &ProfilePicRecord{
		IDRegistro:              regID,
		ContactoKey:             contactoKey,
		JID:                     jid,
		NombreContacto:          nombre,
		Telefono:                telefono,
		Origen:                  cur.Origen,
		EsContacto:              cur.EsContacto,
		Grupos:                  grupos,
		Evento:                  "eliminada",
		RutaArchivo:             cur.UltimaRutaFoto,
		Timestamp:               ts,
		FechaLocal:              fechaLocal,
		PreviousRutaArchivo:     cur.UltimaRutaFoto,
		PreviousTelegramMsgID:   cur.UltimoTelegramMsgID,
		PreviousTelegramTopicID: cur.UltimoTelegramTopicID,
	}, true, nil
}

func (s *Store) UpdateProfilePicTelegramMsg(ctx context.Context, idRegistro int64, contactoKey string, topicID, msgID int) error {
	if idRegistro > 0 {
		_, _ = s.db.ExecContext(ctx, `
			UPDATE fotos_perfil SET telegram_topic_id = ?, telegram_msg_id = ? WHERE id_registro = ?;
		`, topicID, msgID, idRegistro)
	}
	if contactoKey != "" {
		_, _ = s.db.ExecContext(ctx, `
			UPDATE contactos_monitoreados SET ultimo_telegram_topic_id = ?, ultimo_telegram_msg_id = ? WHERE contacto_key = ?;
		`, topicID, msgID, contactoKey)
	}
	return nil
}

func (s *Store) GetStats(ctx context.Context, mediaDir string) (*Stats, error) {
	now := time.Now().In(time.Local)
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local).Unix()

	const statsQuery = `
	SELECT
		COUNT(*) AS total_mensajes,
		COALESCE(SUM(CASE WHEN timestamp >= ? THEN 1 ELSE 0 END), 0) AS hoy_mensajes,
		COALESCE(SUM(CASE WHEN ruta_archivo != '' THEN 1 ELSE 0 END), 0) AS total_archivos,
		COALESCE(SUM(CASE WHEN ruta_archivo != '' AND timestamp >= ? THEN 1 ELSE 0 END), 0) AS hoy_archivos,
		COALESCE(SUM(CASE WHEN eliminado = 1 THEN 1 ELSE 0 END), 0) AS total_eliminados,
		COALESCE(SUM(CASE WHEN eliminado = 1 AND timestamp >= ? THEN 1 ELSE 0 END), 0) AS hoy_eliminados,
		COALESCE(SUM(CASE WHEN es_view_once = 1 THEN 1 ELSE 0 END), 0) AS total_view_once,
		COALESCE(SUM(CASE WHEN es_view_once = 1 AND timestamp >= ? THEN 1 ELSE 0 END), 0) AS hoy_view_once,
		COALESCE(SUM(CASE WHEN editado > 0 THEN 1 ELSE 0 END), 0) AS total_editados,
		COALESCE(SUM(CASE WHEN editado > 0 AND timestamp >= ? THEN 1 ELSE 0 END), 0) AS hoy_editados
	FROM mensajes;
	`

	var st Stats
	err := s.db.QueryRowContext(ctx, statsQuery, startOfDay, startOfDay, startOfDay, startOfDay, startOfDay).Scan(
		&st.TotalMessages,
		&st.TodayMessages,
		&st.TotalFiles,
		&st.TodayFiles,
		&st.TotalDeleted,
		&st.TodayDeleted,
		&st.TotalViewOnce,
		&st.TodayViewOnce,
		&st.TotalEdited,
		&st.TodayEdited,
	)
	if err != nil {
		return nil, fmt.Errorf("error consultando estadísticas: %w", err)
	}

	err = s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*) AS total_estados,
			COALESCE(SUM(CASE WHEN timestamp >= ? THEN 1 ELSE 0 END), 0) AS hoy_estados
		FROM estados;
	`, startOfDay).Scan(&st.TotalStatuses, &st.TodayStatuses)
	if err != nil {
		return nil, fmt.Errorf("error consultando estadísticas de estados: %w", err)
	}

	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM contactos_monitoreados;`).Scan(&st.TrackedContacts)
	_ = s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*) AS total_fotos,
			COALESCE(SUM(CASE WHEN timestamp >= ? THEN 1 ELSE 0 END), 0) AS hoy_fotos
		FROM fotos_perfil;
	`, startOfDay).Scan(&st.TotalProfileChanges, &st.TodayProfileChanges)

	if mediaDir != "" {
		_ = filepath.WalkDir(mediaDir, func(_ string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d == nil || d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err == nil {
				st.MediaDiskBytes += info.Size()
				st.MediaDiskFiles++
			}
			return nil
		})
	}

	return &st, nil
}
