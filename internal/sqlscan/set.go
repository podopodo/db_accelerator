package sqlscan

import "strings"

// settings collects the assignments of one SET statement.
type settings struct {
	count           int
	nextTransaction int  // assignments that only affect the next transaction
	pinned          bool // at least one assignment cannot be replayed
}

// tags: sql_scan
func (c *classifier) setStatement() {
	c.statement.Kind = KindSet
	c.advanceKeyword()
	switch c.current.word {
	case wordTransaction:
		c.statement.Kind = KindSetTransaction
		return
	case wordStatement: // MariaDB: SET STATEMENT x=1 FOR any statement
		c.refuse(RefusedUnknown, "SET STATEMENT is not supported through the accelerator; set the variable for the session instead")
		return
	case wordResource:
		c.refuseAdministrative()
		return
	}
	for {
		c.assignment()
		c.settings.count++
		if c.current.kind == tokenEnd {
			break
		}
		c.advanceKeyword()
	}
	switch {
	case c.settings.nextTransaction == 0 || c.statement.Kind == KindRefused:
	case c.settings.nextTransaction == c.settings.count:
		c.statement.Kind = KindSetTransaction
		c.statement.Settings = nil
	default:
		c.settings.pinned = true
	}
}

// tags: sql_scan
// assignment reads one assignment and leaves current at the comma behind it or
// at the end of the statement.
func (c *classifier) assignment() {
	switch c.current.kind {
	case tokenUserVariable:
		c.skipAssignment()
		return
	case tokenSystemVariable:
		c.systemAssignment()
		return
	case tokenQuotedName:
		c.variable(c.name(c.current))
		return
	case tokenWord:
	default:
		c.refuseUnknown()
		return
	}
	switch c.current.word {
	case wordGlobal, wordPassword, wordAccount:
		c.refuseGlobal()
	case wordDefault: // SET DEFAULT ROLE
		c.refuseGlobal()
	case wordNames:
		c.namesAssignment()
	case wordCharacter:
		c.expectWord(wordSet)
		c.characterSetAssignment()
	case wordCharset:
		c.characterSetAssignment()
	case wordSession, wordLocal:
		c.advanceKeyword()
		if c.current.word == wordTransaction && c.settings.count == 0 {
			c.transactionCharacteristics()
			return
		}
		if !c.current.isName() {
			c.refuseUnknown()
			return
		}
		c.variable(c.name(c.current))
	default:
		c.variable(c.name(c.current))
	}
}

// tags: sql_scan
// skipAssignment pins the statement and moves to the next comma outside
// parentheses.
func (c *classifier) skipAssignment() {
	c.settings.pinned = true
	for c.current.kind != tokenEnd && !(c.isSymbol(',') && c.depth == 0) {
		c.advance()
	}
}

// tags: sql_scan
// systemAssignment reads @@x, @@session.x and the refused global forms.
func (c *classifier) systemAssignment() {
	name := c.name(c.current)
	scope := lookupKeyword(name)
	if scope != wordSession && scope != wordLocal && scope != wordGlobal {
		if isTransactionVariable(name) {
			c.settings.nextTransaction++
		}
		c.variable(name)
		return
	}
	c.advance()
	if !c.isSymbol('.') {
		c.refuseUnknown()
		return
	}
	if scope == wordGlobal {
		c.refuseGlobal()
		return
	}
	c.advance()
	if !c.current.isName() {
		c.refuseUnknown()
		return
	}
	c.variable(c.name(c.current))
}

// tags: sql_scan
// isTransactionVariable names the variables that apply to the next transaction
// only when they are set as @@x without a scope.
func isTransactionVariable(name string) bool {
	switch strings.ToLower(name) {
	case "transaction_isolation", "tx_isolation", "transaction_read_only", "tx_read_only":
		return true
	}
	return false
}

// tags: sql_scan
// variable reads the rest of name = value; current is the name.
func (c *classifier) variable(name string) {
	if c.current.word == wordNonASCII {
		c.refuseAmbiguous()
		return
	}
	c.advance()
	qualified := false
	for c.isSymbol('.') {
		qualified = true
		c.advance()
		c.advance()
	}
	if c.isSymbol(':') {
		c.advance()
	}
	if !c.isSymbol('=') {
		c.refuseUnknown()
		return
	}
	c.advance()
	if c.current.kind == tokenEnd || c.isSymbol(',') {
		c.refuseUnknown()
		return
	}
	name = strings.ToLower(name)
	first := c.current
	value := c.literal()
	if name == "character_set_client" && !c.safeClientCharset(first, value) {
		return
	}
	if qualified || value.kind == notLiteral || !isPlainName(name) || !replayable(name, value) {
		c.skipAssignment()
		return
	}
	setting := Setting{Key: name}
	switch {
	case name == "autocommit":
		setting.SQL = "autocommit=" + value.boolean()
	case strings.HasPrefix(name, "character_set_") || strings.HasPrefix(name, "collation_"):
		setting.SQL = "SESSION " + name + "=" + value.charset()
	default:
		setting.SQL = "SESSION " + name + "=" + value.sql()
	}
	switch name {
	case "tx_isolation":
		setting.Key = "transaction_isolation"
	case "tx_read_only":
		setting.Key = "transaction_read_only"
	}
	c.statement.Settings = append(c.statement.Settings, setting)
}

// tags: sql_scan
// replayable is false for variables that describe one moment, one statement or
// one connection, and for values that make later statements depend on them.
func replayable(name string, value literal) bool {
	switch name {
	case "insert_id", "last_insert_id", "identity", "timestamp", "rand_seed1", "rand_seed2",
		"pseudo_thread_id", "pseudo_slave_mode", "pseudo_replica_mode", "gtid_next", "gtid_seq_no", "server_id", "sql_log_bin",
		"debug", "debug_dbug", "debug_sync", "warning_count", "error_count", "transaction_allow_batching", "profiling",
		"transaction": // the word is not a variable and would read as SET SESSION TRANSACTION
		return false
	case "character_set_database", "collation_database": // USE sets them as well
		return false
	case "autocommit":
		return value.boolean() != ""
	case "sql_auto_is_null": // makes WHERE id IS NULL read the last insert ID
		return value.boolean() == "0"
	}
	return true
}

// tags: sql_scan
func (c *classifier) transactionCharacteristics() {
	const isolation, access = "transaction_isolation", "transaction_read_only"
	for {
		c.advanceKeyword()
		key, words := isolation, ""
		switch c.current.word {
		case wordIsolation:
			c.expectWord(wordLevel)
			c.advanceKeyword()
			first := c.current.word
			switch first {
			case wordSerializable:
				words = "SERIALIZABLE"
			case wordRead:
				c.advanceKeyword()
				switch c.current.word {
				case wordCommitted:
					words = "READ COMMITTED"
				case wordUncommitted:
					words = "READ UNCOMMITTED"
				}
			case wordRepeatable:
				c.expectWord(wordRead)
				words = "REPEATABLE READ"
			}
			if words != "" {
				words = "ISOLATION LEVEL " + words
			}
		case wordRead:
			key = access
			c.advanceKeyword()
			switch c.current.word {
			case wordOnly:
				words = "READ ONLY"
			case wordWrite:
				words = "READ WRITE"
			}
		}
		c.advance()
		if words == "" || c.current.kind != tokenEnd && !c.isSymbol(',') {
			c.refuseUnknown()
			return
		}
		c.statement.Settings = append(c.statement.Settings, Setting{Key: key, SQL: "SESSION TRANSACTION " + words})
		if c.current.kind == tokenEnd {
			return
		}
	}
}
