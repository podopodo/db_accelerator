package sqlscan

import "strings"

// tags: sql_scan
// Scan classifies one client statement. Statements without a SET or a quoted
// database name do not allocate.
func Scan(query string, options Options) Statement {
	statement, versions := scanReading(query, options, everyVersion)
	if versions.count == 0 {
		return statement
	}
	return scanReadings(query, options, statement, versions)
}

// tags: sql_scan
// scanReadings combines the ways servers of different versions read executable
// comments: run none of them, run those up to each version that occurs, or run
// all of them, which is the statement passed in. A reading can end a comment
// earlier than another one and uncover new versions, so the set can grow.
func scanReadings(query string, options Options, statement Statement, versions versionSet) Statement {
	for index := -1; index < versions.count; index++ {
		if versions.count > maximumVersions {
			return refusal(RefusedUnknown, "too many different version comments in one statement")
		}
		limit := int32(noVersion)
		if index >= 0 {
			limit = versions.values[index]
		}
		reading, found := scanReading(query, options, limit)
		statement = combine(statement, reading)
		for _, version := range found.values[:min(found.count, maximumVersions)] {
			versions.add(version)
		}
	}
	return statement
}

// tags: sql_scan
func scanReading(query string, options Options, limit int32) (Statement, versionSet) {
	c := classifier{scanner: scanner{query: query, options: options, limit: limit}}
	c.classify()
	return c.result(), c.scanner.versions
}

// tags: sql_scan
// combine returns a result that is safe for both readings of a statement.
func combine(a, b Statement) Statement {
	switch {
	case a.Kind == KindEmpty:
		return b
	case b.Kind == KindEmpty || a.Kind == KindRefused:
		return a
	case b.Kind == KindRefused:
		return b
	case a.Kind != b.Kind || a.Database != b.Database:
		return refusal(RefusedUnknown, "the meaning of this statement depends on the server version")
	}
	if a.Pin == PinNone {
		a.Pin = b.Pin
	}
	if !equalSettings(a.Settings, b.Settings) {
		a.Settings = nil
		if a.Pin == PinNone {
			a.Pin = PinSessionSetting
		}
	}
	a.ReadsInsertID = a.ReadsInsertID || b.ReadsInsertID
	a.ReadsFoundRows = a.ReadsFoundRows || b.ReadsFoundRows
	a.ReadsRowCount = a.ReadsRowCount || b.ReadsRowCount
	a.ReadsWarnings = a.ReadsWarnings || b.ReadsWarnings
	a.ReadsConnectionID = a.ReadsConnectionID || b.ReadsConnectionID
	a.CalcFoundRows = a.CalcFoundRows || b.CalcFoundRows
	a.SetsInsertID = a.SetsInsertID || b.SetsInsertID
	return a
}

// tags: sql_scan
func equalSettings(a, b []Setting) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if a[index] != b[index] {
			return false
		}
	}
	return true
}

// tags: sql_scan
func refusal(reason Refusal, message string) Statement {
	return Statement{Kind: KindRefused, Refusal: reason, Message: message}
}

// classifier reads one statement token by token. advance looks at every token
// for state that any statement can touch; the methods named after statements
// only decide the Kind and what belongs to that statement alone.
type classifier struct {
	scanner   scanner
	statement Statement
	current   token
	previous  token
	depth     int // open parentheses

	accounts       bool // user@host is an account here, not a variable
	systemVariable bool // the previous tokens are @@x or @@x.
	nativeSchema   bool // the current name is qualified by a schema of native functions
	insertIDCall   bool // the previous tokens are LAST_INSERT_ID(
	previousValue  bool // the previous tokens are PREVIOUS VALUE
	userVariable   bool
	userLock       bool

	program  program
	settings settings
}

// tags: sql_scan
// result applies the pins found in the tokens. State that belongs to the
// statement itself names the pin before variables and locks inside it.
func (c *classifier) result() Statement {
	if c.statement.Kind == KindRefused {
		return refusal(c.statement.Refusal, c.statement.Message)
	}
	switch {
	case c.statement.Pin != PinNone:
	case c.userVariable:
		c.statement.Pin = PinUserVariable
	case c.userLock:
		c.statement.Pin = PinUserLock
	case c.settings.pinned:
		c.statement.Pin = PinSessionSetting
	}
	if c.statement.Pin != PinNone {
		c.statement.Settings = nil
	}
	return c.statement
}

// tags: sql_scan
// refuse ends the scan. The first reason wins.
func (c *classifier) refuse(reason Refusal, message string) {
	if c.statement.Kind != KindRefused {
		c.statement = refusal(reason, message)
	}
	c.current = token{}
}

// tags: sql_scan
func (c *classifier) refuseUnknown() {
	c.refuse(RefusedUnknown, "this statement is not supported through the accelerator")
}

// tags: sql_scan
func (c *classifier) refuseAdministrative() {
	c.refuse(RefusedAdministrative, "administrative statements must be sent directly to the database server")
}

// tags: sql_scan
func (c *classifier) refuseGlobal() {
	c.refuse(RefusedGlobalSetting, "server-wide settings, roles and passwords cannot be changed through the accelerator")
}

// tags: sql_scan
func (c *classifier) refuseAmbiguous() {
	c.refuse(RefusedCharset, "a keyword next to non-ASCII characters is ambiguous in some client character sets")
}

// tags: sql_scan
// advance reads the next token of the statement and records the state it
// touches. After the end or a refusal, current stays at tokenEnd.
func (c *classifier) advance() {
	if c.statement.Kind == KindRefused {
		return
	}
	c.previous = c.current
	c.current = c.scanner.next()
	if c.program.body {
		c.programToken()
		return
	}
	if c.insertIDCall {
		c.insertIDCall = false
		if c.isSymbol(')') {
			c.statement.ReadsInsertID = true
		} else {
			c.statement.SetsInsertID = true
		}
	}
	if c.current.word == wordNonASCII && hidesKeyword(c.name(c.current)) {
		c.refuseAmbiguous()
		return
	}
	wasSystemVariable := c.systemVariable
	c.systemVariable = false
	switch c.current.kind {
	case tokenWord:
		if c.current.word != wordNone {
			c.observeWord()
		}
		if wasSystemVariable && c.current.afterDot {
			c.observeSystemVariable(c.text(c.current))
		}
	case tokenQuotedName:
		if wasSystemVariable && c.current.afterDot {
			c.observeSystemVariable(c.name(c.current))
		}
	case tokenUserVariable:
		if !c.accounts || !c.previous.isName() && c.previous.kind != tokenString {
			c.userVariable = true
		}
	case tokenSystemVariable:
		c.systemVariable = true
		c.observeSystemVariable(c.name(c.current))
	case tokenSymbol:
		switch c.current.symbol {
		case '(':
			c.depth++
			if c.previous.isName() {
				c.observeCall()
			}
		case ')':
			c.depth--
		case '.':
			c.systemVariable = wasSystemVariable
			c.nativeSchema = c.scanner.options.MariaDB && c.previous.isName() && lookupKeyword(c.name(c.previous)) == wordNativeSchema
		case ';':
			c.endStatement()
		}
	case tokenMalformed, tokenAmbiguous:
		c.refuseToken()
	}
}

// tags: sql_scan
func (c *classifier) refuseToken() {
	if c.current.kind == tokenAmbiguous {
		c.refuseAmbiguous()
		return
	}
	c.refuse(RefusedMalformed, "the statement contains an unterminated string, name or comment")
}

// tags: sql_scan
// endStatement handles a semicolon. Only comments may follow it.
func (c *classifier) endStatement() {
	c.current = c.scanner.next()
	if c.current.kind != tokenEnd {
		c.refuse(RefusedMultiStatement, "send one statement at a time")
	}
}

// tags: sql_scan
func (c *classifier) observeWord() {
	switch c.current.word {
	case wordFile:
		if c.previous.word == wordInto {
			c.refuseFileAccess()
		}
	case wordCalcFoundRows:
		c.statement.CalcFoundRows = true
	case wordValue:
		c.previousValue = c.scanner.options.MariaDB && c.previous.word == wordPrevious
	case wordFor:
		if c.previousValue && c.previous.word == wordValue {
			c.refuseSequence()
		}
	}
}

// tags: sql_scan
func (c *classifier) refuseFileAccess() {
	c.refuse(RefusedFileAccess, "reading or writing files is not allowed through the accelerator")
}

// tags: sql_scan
func (c *classifier) refuseSequence() {
	c.refuse(RefusedUnknown, "the last value of a sequence or transaction is only known to one database connection")
}

// tags: sql_scan
// observeCall handles the name before an opening parenthesis. The server runs
// a native function for a quoted name too, and MariaDB also for one qualified
// by mariadb_schema. Any other qualified name is a stored function.
func (c *classifier) observeCall() {
	if c.previous.afterDot && !c.nativeSchema {
		return
	}
	function := c.previous.word
	if function == wordNone && (c.previous.afterDot || c.previous.kind == tokenQuotedName) {
		function = lookupKeyword(c.name(c.previous))
	}
	switch function {
	case wordLockFunction:
		c.userLock = true
	case wordFileFunction:
		c.refuseFileAccess()
	case wordInsertID:
		c.insertIDCall = true
	case wordFoundRows:
		c.statement.ReadsFoundRows = true
	case wordRowCount:
		c.statement.ReadsRowCount = true
	case wordConnectionID:
		c.statement.ReadsConnectionID = true
	case wordLastValue:
		if c.scanner.options.MariaDB {
			c.refuseSequence()
		}
	}
}

// tags: sql_scan
func (c *classifier) observeSystemVariable(name string) {
	switch lookupKeyword(name) {
	case wordInsertID, wordIdentity:
		c.statement.ReadsInsertID = true
	case wordWarningCount:
		c.statement.ReadsWarnings = true
	case wordThreadID:
		c.statement.ReadsConnectionID = true
	case wordLastGTID:
		c.refuseSequence()
	}
}

// tags: sql_scan
// advanceKeyword is advance for a place where the grammar expects a keyword.
func (c *classifier) advanceKeyword() {
	c.advance()
	if c.current.kind == tokenWord && c.current.word == wordNonASCII {
		c.refuseAmbiguous()
	}
}

// tags: sql_scan
func (c *classifier) drain() {
	for c.current.kind != tokenEnd {
		c.advance()
	}
}

// tags: sql_scan
func (c *classifier) isSymbol(symbol byte) bool {
	return c.current.kind == tokenSymbol && c.current.symbol == symbol
}

// tags: sql_scan
func (t token) isName() bool {
	return t.kind == tokenWord || t.kind == tokenQuotedName
}

// tags: sql_scan
func (c *classifier) text(t token) string {
	return c.scanner.query[t.start:t.end]
}

// tags: sql_scan
// name returns a name or variable without @ and quotes. Doubled quotes stay.
func (c *classifier) name(t token) string {
	text := strings.TrimLeft(c.text(t), "@")
	if len(text) >= 2 && characters[text[0]] == characterOther {
		return text[1 : len(text)-1]
	}
	return text
}
