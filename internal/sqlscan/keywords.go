package sqlscan

// keyword identifies the words that change how a statement is classified.
// Words with the same effect share one value.
type keyword uint8

const (
	wordNone     keyword = iota
	wordNonASCII         // an unquoted name or variable with bytes outside ASCII

	// First words.
	wordSelect // also TABLE and VALUES where a query is expected
	wordShow
	wordExplain
	wordWith
	wordModify // INSERT UPDATE DELETE REPLACE
	wordDo
	wordCreate
	wordAlter
	wordDrop
	wordOtherDDL // TRUNCATE RENAME GRANT REVOKE
	wordAnalyze
	wordMaintain // OPTIMIZE CHECK REPAIR
	wordBegin
	wordStart
	wordCommit
	wordRollback
	wordSavepoint
	wordRelease
	wordSet
	wordUse
	wordCall
	wordLock
	wordUnlock
	wordFlush
	wordPrepare // PREPARE EXECUTE DEALLOCATE
	wordHandler
	wordGet
	wordLoad
	wordAdministrative

	// Words inside statements.
	wordTable
	wordTables
	wordValues
	wordView
	wordInstance
	wordWork
	wordTransaction
	wordReplica // SLAVE REPLICA GROUP_REPLICATION ALL
	wordTo
	wordOnly
	wordWrite
	wordRead
	wordExport
	wordFor
	wordIndex
	wordData
	wordDiagnostics
	wordCurrent // CURRENT STACKED
	wordLocal
	wordNoWriteToBinlog
	wordFormat
	wordTemporary
	wordOr
	wordDefiner
	wordProgram // PROCEDURE FUNCTION TRIGGER
	wordEvent
	wordAccount // USER ROLE
	wordSchemaObject
	wordGrants
	wordWarnings
	wordErrors
	wordCount
	wordInto
	wordFile // OUTFILE DUMPFILE
	wordCalcFoundRows
	wordPrevious
	wordValue

	// Stored program blocks.
	wordCase
	wordEnd
	wordFlow // IF LOOP REPEAT WHILE; FOR has its own value

	// SET.
	wordSession
	wordGlobal
	wordNames
	wordCharacter
	wordCharset
	wordCollate
	wordPassword
	wordStatement
	wordResource
	wordIsolation
	wordLevel
	wordUncommitted
	wordCommitted
	wordRepeatable
	wordSerializable
	wordConstant // ON OFF TRUE FALSE NULL
	wordDefault
	wordCurrentValue // CURRENT_USER and other functions called without parentheses

	// Functions and system variables.
	wordLockFunction
	wordFileFunction
	wordInsertID
	wordIdentity
	wordFoundRows
	wordRowCount
	wordConnectionID
	wordLastValue
	wordNativeSchema
	wordWarningCount
	wordThreadID
	wordLastGTID
)

var keywords = map[string]keyword{
	"select": wordSelect, "show": wordShow, "desc": wordExplain, "describe": wordExplain, "explain": wordExplain,
	"with": wordWith, "insert": wordModify, "update": wordModify, "delete": wordModify, "replace": wordModify, "do": wordDo,
	"create": wordCreate, "alter": wordAlter, "drop": wordDrop, "truncate": wordOtherDDL, "rename": wordOtherDDL,
	"grant": wordOtherDDL, "revoke": wordOtherDDL, "analyze": wordAnalyze, "optimize": wordMaintain, "check": wordMaintain,
	"repair": wordMaintain, "begin": wordBegin, "start": wordStart, "commit": wordCommit, "rollback": wordRollback,
	"savepoint": wordSavepoint, "release": wordRelease, "set": wordSet, "use": wordUse, "call": wordCall, "lock": wordLock,
	"unlock": wordUnlock, "flush": wordFlush, "prepare": wordPrepare, "execute": wordPrepare, "deallocate": wordPrepare,
	"handler": wordHandler, "get": wordGet, "load": wordLoad,
	"shutdown": wordAdministrative, "kill": wordAdministrative, "reset": wordAdministrative, "purge": wordAdministrative,
	"change": wordAdministrative, "stop": wordAdministrative, "install": wordAdministrative, "uninstall": wordAdministrative,
	"clone": wordAdministrative, "binlog": wordAdministrative, "restart": wordAdministrative, "import": wordAdministrative,
	"xa": wordAdministrative,

	"table": wordTable, "tables": wordTables, "values": wordValues, "view": wordView, "instance": wordInstance, "work": wordWork,
	"transaction": wordTransaction, "slave": wordReplica, "replica": wordReplica, "group_replication": wordReplica, "all": wordReplica,
	"to": wordTo, "only": wordOnly, "write": wordWrite, "read": wordRead, "export": wordExport, "for": wordFor, "index": wordIndex,
	"data": wordData, "xml": wordData, "diagnostics": wordDiagnostics, "current": wordCurrent, "stacked": wordCurrent,
	"local": wordLocal, "no_write_to_binlog": wordNoWriteToBinlog, "format": wordFormat, "temporary": wordTemporary, "or": wordOr,
	"definer": wordDefiner, "procedure": wordProgram, "function": wordProgram, "trigger": wordProgram, "event": wordEvent,
	"user": wordAccount, "role": wordAccount, "database": wordSchemaObject, "schema": wordSchemaObject, "sequence": wordSchemaObject,
	"server": wordSchemaObject, "tablespace": wordSchemaObject, "logfile": wordSchemaObject, "package": wordSchemaObject,
	"grants": wordGrants, "warnings": wordWarnings, "errors": wordErrors, "count": wordCount, "into": wordInto, "outfile": wordFile,
	"dumpfile": wordFile, "sql_calc_found_rows": wordCalcFoundRows, "previous": wordPrevious, "value": wordValue,

	"case": wordCase, "end": wordEnd, "if": wordFlow, "loop": wordFlow, "repeat": wordFlow, "while": wordFlow,

	"session": wordSession, "global": wordGlobal, "persist": wordGlobal, "persist_only": wordGlobal, "names": wordNames,
	"character": wordCharacter, "char": wordCharacter, "charset": wordCharset, "collate": wordCollate, "password": wordPassword,
	"statement": wordStatement, "resource": wordResource, "isolation": wordIsolation, "level": wordLevel,
	"uncommitted": wordUncommitted, "committed": wordCommitted, "repeatable": wordRepeatable, "serializable": wordSerializable,
	"on": wordConstant, "off": wordConstant, "true": wordConstant, "false": wordConstant, "null": wordConstant, "default": wordDefault,
	"current_user": wordCurrentValue, "current_role": wordCurrentValue, "current_date": wordCurrentValue, "current_time": wordCurrentValue,
	"current_timestamp": wordCurrentValue, "localtime": wordCurrentValue, "localtimestamp": wordCurrentValue, "utc_date": wordCurrentValue,
	"utc_time": wordCurrentValue, "utc_timestamp": wordCurrentValue,

	"load_file": wordFileFunction, "get_lock": wordLockFunction, "release_lock": wordLockFunction, "release_all_locks": wordLockFunction,
	"service_get_write_locks": wordLockFunction, "service_get_read_locks": wordLockFunction, "service_release_locks": wordLockFunction,
	"last_insert_id": wordInsertID, "identity": wordIdentity, "found_rows": wordFoundRows, "row_count": wordRowCount,
	"connection_id": wordConnectionID, "ps_current_thread_id": wordConnectionID, "lastval": wordLastValue,
	"mariadb_schema": wordNativeSchema, "oracle_schema": wordNativeSchema, "maxdb_schema": wordNativeSchema,
	"warning_count": wordWarningCount, "error_count": wordWarningCount, "pseudo_thread_id": wordThreadID, "last_gtid": wordLastGTID,
}

const longestKeyword = 24

// keywordLengths holds, for each first letter, a bit for every keyword length.
// It spares the map lookup for most table and column names.
var keywordLengths = func() (lengths [256]uint32) {
	for word := range keywords {
		if len(word) > longestKeyword {
			panic("sqlscan: longestKeyword is too small for " + word)
		}
		lengths[word[0]] |= 1 << len(word)
	}
	return lengths
}()

// tags: sql_scan
// lookupKeyword ignores ASCII case and does not allocate.
func lookupKeyword(word string) keyword {
	if word == "" || len(word) > longestKeyword || keywordLengths[lowerASCII(word[0])]&(1<<len(word)) == 0 {
		return wordNone
	}
	var lower [longestKeyword]byte
	for index := range len(word) {
		lower[index] = lowerASCII(word[index])
	}
	return keywords[string(lower[:len(word)])]
}

// tags: sql_scan
func lowerASCII(value byte) byte {
	if value >= 'A' && value <= 'Z' {
		return value + 'a' - 'A'
	}
	return value
}

// tags: sql_scan
// hidesKeyword reports whether a word with non-ASCII bytes contains a word that
// matters for connection state. In single-byte client character sets some of
// those bytes are spaces, so the server may see two words where the scanner
// sees one.
func hidesKeyword(word string) bool {
	start := 0
	for index := 0; index <= len(word); index++ {
		if index < len(word) && word[index] < 0x80 {
			continue
		}
		switch lookupKeyword(word[start:index]) {
		case wordInto, wordLockFunction, wordInsertID, wordFoundRows, wordRowCount, wordConnectionID, wordLastValue, wordNativeSchema,
			wordIdentity, wordWarningCount, wordThreadID, wordLastGTID, wordFile, wordCalcFoundRows, wordTemporary, wordGlobal:
			return true
		}
		start = index + 1
	}
	return false
}
