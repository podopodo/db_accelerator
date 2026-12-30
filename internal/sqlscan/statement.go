package sqlscan

// Options describe how the server session reads SQL text.
type Options struct {
	NoBackslashEscapes bool // sql_mode NO_BACKSLASH_ESCAPES: backslash is an ordinary character in strings
	ANSIQuotes         bool // sql_mode ANSI_QUOTES, also part of ANSI: "x" is an identifier, not a string
	MariaDB            bool // server vendor; decides whether /*M! ... */ is executable
}

// Kind is what a statement does, as far as the gateway needs to know.
type Kind uint8

const (
	KindEmpty Kind = iota
	KindRead
	KindWrite
	KindDDL
	KindBegin
	KindCommit
	KindRollback
	KindSavepoint // also RELEASE SAVEPOINT and ROLLBACK TO
	KindSet
	KindSetTransaction // applies to the next transaction only
	KindUse
	KindCall
	KindLockTables
	KindUnlockTables
	KindShowWarnings
	KindShowErrors
	KindShowWarningCount
	KindShowErrorCount
	KindRefused
)

var kindNames = [...]string{
	KindEmpty:            "empty",
	KindRead:             "read",
	KindWrite:            "write",
	KindDDL:              "ddl",
	KindBegin:            "begin",
	KindCommit:           "commit",
	KindRollback:         "rollback",
	KindSavepoint:        "savepoint",
	KindSet:              "set",
	KindSetTransaction:   "set_transaction",
	KindUse:              "use",
	KindCall:             "call",
	KindLockTables:       "lock_tables",
	KindUnlockTables:     "unlock_tables",
	KindShowWarnings:     "show_warnings",
	KindShowErrors:       "show_errors",
	KindShowWarningCount: "show_warning_count",
	KindShowErrorCount:   "show_error_count",
	KindRefused:          "refused",
}

// tags: sql_scan
// String returns a stable snake_case name for logs and metrics.
func (k Kind) String() string {
	if int(k) < len(kindNames) {
		return kindNames[k]
	}
	return "unknown"
}

// Pin says that a statement creates state only its physical connection has.
// The names are stable because metrics expose them.
type Pin string

const (
	PinNone           Pin = ""
	PinUserVariable   Pin = "user_variable"
	PinTemporaryTable Pin = "temporary_table"
	PinUserLock       Pin = "user_lock"
	PinSessionSetting Pin = "session_setting" // a SET that cannot be replayed on another connection
	PinStoredCode     Pin = "stored_code"
	PinTableLock      Pin = "table_lock"
	PinSQLPrepare     Pin = "sql_prepare"
	PinHandler        Pin = "handler"
)

// Refusal is a stable metric category for a statement that must not run.
type Refusal string

const (
	RefusedMultiStatement Refusal = "multi_statement"
	RefusedFileAccess     Refusal = "file_access"
	RefusedGlobalSetting  Refusal = "global_setting"
	RefusedCharset        Refusal = "unsafe_charset"
	RefusedAdministrative Refusal = "administrative"
	RefusedMalformed      Refusal = "malformed"
	RefusedUnknown        Refusal = "unsupported_statement"
)

// Setting is one session setting that can be applied again on any connection.
//
// Settings overlap: NAMES also changes character_set_results, for example. A
// caller that keeps one value per Key must move a Key to the end when it is set
// again, and replay in that order.
type Setting struct {
	Key string // "names" for SET NAMES, otherwise the lower-case variable name
	SQL string // canonical text that applies the setting after "SET "
}

// Statement is the result of scanning one client statement.
type Statement struct {
	Kind    Kind
	Pin     Pin
	Refusal Refusal
	Message string // explains a refusal to the client; never contains text from the statement

	// Reads of connection-local results left by an earlier statement. The SHOW
	// WARNINGS and SHOW ERRORS family is reported by Kind only.
	ReadsInsertID     bool // LAST_INSERT_ID() without argument, @@last_insert_id, @@identity
	ReadsFoundRows    bool // FOUND_ROWS()
	ReadsRowCount     bool // ROW_COUNT()
	ReadsWarnings     bool // @@warning_count, @@error_count, GET DIAGNOSTICS
	ReadsConnectionID bool // CONNECTION_ID(), PS_CURRENT_THREAD_ID(), @@pseudo_thread_id

	CalcFoundRows bool // SQL_CALC_FOUND_ROWS is present
	SetsInsertID  bool // LAST_INSERT_ID(expr)

	// Settings is only used by KindSet. It is not empty when every assignment
	// can be replayed, and then Pin is PinNone.
	Settings []Setting
	// Database is only used by KindUse.
	Database string
}
