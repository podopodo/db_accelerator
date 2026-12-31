package gateway

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/podopodo/db_accelerator/internal/sqlscan"
	"github.com/podopodo/db_accelerator/internal/wire"
)

// profile is the ordered list of session settings a client has chosen. Any
// connection with the same profile behaves the same for that client.
type profile struct {
	entries []sqlscan.Setting
	key     string
}

// tags: session_settings
func newProfile(entries []sqlscan.Setting) profile {
	parts := make([]string, len(entries))
	for index, entry := range entries {
		parts[index] = entry.SQL
	}
	return profile{entries: entries, key: strings.Join(parts, ", ")}
}

// tags: session_settings
func namesSetting(value collation) sqlscan.Setting {
	return sqlscan.Setting{Key: "names", SQL: "NAMES " + value.charset + " COLLATE " + value.name}
}

// tags: session_settings
func isCharsetKey(key string) bool {
	switch key {
	case "names", "character_set", "character_set_client", "character_set_connection", "character_set_results", "collation_connection":
		return true
	}
	return false
}

// mayWarnLater reports that settings which gave a warning can still be applied
// at another time. Other values, such as a number out of range, can turn from a
// warning into an error when sql_mode changes.
// tags: session_settings, session_diagnostics
func mayWarnLater(settings []sqlscan.Setting) bool {
	for _, setting := range settings {
		if setting.Key != "names" && setting.Key != "sql_mode" {
			return false
		}
	}
	return true
}

// standsAlone reports that a setting neither changes others nor is changed by
// them. Repeating it then changes nothing. Applications often do: WordPress
// selects its schema again after it has set sql_mode.
// tags: session_settings
func standsAlone(key string) bool { return key == "database" || key == "sql_mode" }

// with returns the profile after the client applied more settings. A later
// value replaces an earlier one; SET NAMES replaces every charset setting.
// tags: session_settings
func (p profile) with(settings []sqlscan.Setting) profile {
	entries := append([]sqlscan.Setting(nil), p.entries...)
	for _, setting := range settings {
		if current, ok := (profile{entries: entries}).entry(setting.Key); ok && current == setting && standsAlone(setting.Key) {
			continue
		}
		kept := entries[:0]
		for _, entry := range entries {
			if entry.Key != setting.Key && !(setting.Key == "names" && isCharsetKey(entry.Key)) {
				kept = append(kept, entry)
			}
		}
		entries = kept
		if setting.Key == "autocommit" && setting.SQL == "autocommit=1" {
			// This is what a fresh connection already has.
			continue
		}
		entries = append(entries, setting)
	}
	return newProfile(entries)
}

// tags: session_settings
func (p profile) without(key string) profile {
	var kept []sqlscan.Setting
	for _, entry := range p.entries {
		if entry.Key != key {
			kept = append(kept, entry)
		}
	}
	return newProfile(kept)
}

// shapesText reports a setting that decides what the text of a statement means:
// the schema of its tables, its quotes and its characters.
// tags: session_settings, prepared_statements
func shapesText(key string) bool {
	return key == "database" || key == "sql_mode" || isCharsetKey(key)
}

// textSettings splits p into the settings that shape the text of statements and
// the others.
// tags: session_settings, prepared_statements
func (p profile) textSettings() (text, others profile) {
	var shaping, rest []sqlscan.Setting
	for _, entry := range p.entries {
		if shapesText(entry.Key) {
			shaping = append(shaping, entry)
		} else {
			rest = append(rest, entry)
		}
	}
	return newProfile(shaping), newProfile(rest)
}

// readingAs returns p with the settings of then that shape the text of
// statements. A schema stays selected if then has none, because a connection
// cannot go back to that.
// tags: session_settings, prepared_statements
func (p profile) readingAs(then profile) profile {
	if p.key == then.key {
		return p
	}
	now, others := p.textSettings()
	wanted, _ := then.textSettings()
	if schema, selected := now.entry("database"); selected {
		if _, had := wanted.entry("database"); !had {
			wanted = wanted.with([]sqlscan.Setting{schema})
		}
	}
	if now.key == wanted.key {
		return p
	}
	return newProfile(append(others.entries, wanted.entries...))
}

// tags: session_settings
func (p profile) entry(key string) (sqlscan.Setting, bool) {
	for _, entry := range p.entries {
		if entry.Key == key {
			return entry, true
		}
	}
	return sqlscan.Setting{}, false
}

// tags: session_settings
func (p profile) autocommit() bool {
	_, changed := p.entry("autocommit")
	return !changed
}

// overwrites reports whether applying p on top of current leaves nothing of
// current behind.
// tags: session_settings
func (p profile) overwrites(current []sqlscan.Setting) bool {
	_, setsNames := p.entry("names")
	for _, entry := range current {
		if _, ok := p.entry(entry.Key); !ok && !(setsNames && isCharsetKey(entry.Key)) {
			return false
		}
	}
	return true
}

// statements returns the SET and USE statements that apply p.
// tags: session_settings
func (p profile) statements() []string {
	var combined []string
	var separate []string
	for _, entry := range p.entries {
		switch {
		case entry.Key == "database":
			separate = append(separate, entry.SQL)
			continue
		case strings.HasPrefix(entry.SQL, "SESSION TRANSACTION "):
			separate = append(separate, "SET "+entry.SQL)
			continue
		}
		combined = append(combined, entry.SQL)
	}
	if len(combined) > 0 {
		separate = append([]string{"SET " + strings.Join(combined, ", ")}, separate...)
	}
	return separate
}

// errSchemaSelected marks a connection that cannot serve a client without a
// schema, because MySQL has no way to deselect one.
var errSchemaSelected = errors.New("connection has a schema selected")

// linkState is what the gateway knows about one physical connection.
type linkState struct {
	settings profile
	unknown  bool // settings cannot be trusted; reset before use
	schema   bool // a schema is selected; a reset does not undo that
	prepared preparedCache
}

// tags: session_settings
func stateOf(conn *databaseConn) *linkState { return conn.Attached.(*linkState) }

// tags: session_settings, connection_pool
func hasSettings(conn *databaseConn, want profile) bool {
	return conn.Attached != nil && !stateOf(conn).unknown && conn.Profile == want.key
}

// prepareLink gives the connection the session settings the client expects.
// Nothing is sent when they already match, which is the common case.
// tags: session_settings, connection_pool
func (s *Service) prepareLink(ctx context.Context, conn *databaseConn, want profile) error {
	if hasSettings(conn, want) {
		return nil
	}
	state := stateOf(conn)
	_, wantsSchema := want.entry("database")
	if state.schema && !wantsSchema {
		return errSchemaSelected
	}
	if state.unknown || !want.overwrites(state.settings.entries) {
		if err := s.resetLink(ctx, conn); err != nil {
			return err
		}
	}
	s.settingChanges.Add(1)
	for _, statement := range want.statements() {
		if _, err := conn.Link.Exec(ctx, statement); err != nil {
			state.unknown = true
			return err
		}
	}
	s.recordSettings(conn, want)
	return nil
}

// tags: session_settings
func (s *Service) recordSettings(conn *databaseConn, now profile) {
	state := stateOf(conn)
	state.settings = now
	state.unknown = false
	conn.Profile = now.key
	if _, selected := now.entry("database"); selected {
		state.schema = true
	}
}

// resetLink returns the connection to its state after login: transaction rolled
// back, locks, temporary tables, user variables and prepared statements gone.
// tags: session_settings, connection_pool, failure_recovery
func (s *Service) resetLink(ctx context.Context, conn *databaseConn) error {
	state := stateOf(conn)
	state.unknown = true
	conn.Profile = ""
	s.sessionResets.Add(1)
	if err := conn.Link.ResetSession(ctx); err != nil {
		return err
	}
	state.settings = profile{}
	state.unknown = false
	state.prepared.forgetAll()
	return nil
}

// settingCache remembers settings the database accepted. Frameworks send the
// same SET on every connect; repeating one needs no database round trip because
// the settings are applied before the next query.
//
// Some values give a warning, such as most values of sql_mode in MySQL 8. It
// belongs to the whole statement, and its text depends on the session, so it is
// kept for exactly that statement in a session with exactly these settings.
type settingCache struct {
	mu       sync.RWMutex
	accepted map[string]struct{}
	warned   map[string]diagnostics
}

const (
	maxAcceptedSettings = 1024
	maxSettingBytes     = 8 << 10 // longer texts and warning lists are not remembered
)

// tags: session_settings
func (c *settingCache) knows(settings []sqlscan.Setting) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, setting := range settings {
		if setting.Key == "autocommit" {
			continue
		}
		if _, ok := c.accepted[setting.SQL]; !ok {
			return false
		}
	}
	return true
}

// tags: session_settings
func (c *settingCache) remember(settings []sqlscan.Setting) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.accepted == nil || len(c.accepted) >= maxAcceptedSettings {
		c.accepted = make(map[string]struct{})
	}
	for _, setting := range settings {
		if len(setting.SQL) <= maxSettingBytes {
			c.accepted[setting.SQL] = struct{}{}
		}
	}
}

// tags: session_settings, session_diagnostics
func warnedKey(before profile, settings []sqlscan.Setting) string {
	return before.key + "\x00" + newProfile(settings).key
}

// warnings returns what the database warned of when a session with the settings
// before made these.
// tags: session_settings, session_diagnostics
func (c *settingCache) warnings(before profile, settings []sqlscan.Setting) (diagnostics, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.warned) == 0 {
		return diagnostics{}, false
	}
	notes, ok := c.warned[warnedKey(before, settings)]
	return notes, ok
}

// tags: session_settings, session_diagnostics
func (c *settingCache) rememberWarnings(before profile, settings []sqlscan.Setting, notes diagnostics) {
	key := warnedKey(before, settings)
	if len(notes.frames) == 0 || len(notes.frames)+len(key) > maxSettingBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.warned == nil || len(c.warned) >= maxAcceptedSettings {
		c.warned = make(map[string]diagnostics)
	}
	c.warned[key] = notes
}

// tags: session_settings
func (c *settingCache) clear() {
	c.mu.Lock()
	c.accepted, c.warned = nil, nil
	c.mu.Unlock()
}

// tags: session_settings
func isServerError(err error) bool {
	var server *wire.ServerError
	return errors.As(err, &server)
}
