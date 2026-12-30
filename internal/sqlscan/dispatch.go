package sqlscan

import "strings"

// tags: sql_scan
// classify decides the Kind from the first words and scans the rest.
func (c *classifier) classify() {
	c.advanceKeyword()
	parenthesized := false
	for c.isSymbol('(') {
		parenthesized = true
		c.advanceKeyword()
	}
	if c.current.kind == tokenEnd && !parenthesized {
		return
	}
	switch c.current.word {
	case wordSelect, wordTable, wordValues:
		c.statement.Kind = KindRead
	case wordWith:
		c.withStatement()
	default:
		if parenthesized {
			c.refuseUnknown()
			return
		}
		c.classifyStatement()
	}
	c.drain()
	if c.program.trailing {
		c.refuse(RefusedMultiStatement, "send one statement at a time")
	}
}

// tags: sql_scan
func (c *classifier) classifyStatement() {
	first := c.current.word
	switch first {
	case wordExplain:
		c.statement.Kind = KindRead
	case wordModify, wordDo:
		c.statement.Kind = KindWrite
	case wordShow:
		c.showStatement()
	case wordCreate, wordAlter, wordDrop:
		c.schemaStatement(first)
	case wordOtherDDL:
		c.statement.Kind = KindDDL
		c.accounts = true
	case wordAnalyze:
		c.analyzeStatement()
	case wordMaintain:
		c.statement.Kind = KindDDL
		c.advanceLocal()
		if word := c.current.word; word != wordTable && word != wordTables && word != wordView {
			c.refuseUnknown()
		}
	case wordBegin:
		c.statement.Kind = KindBegin
		c.advanceKeyword()
		if c.current.word == wordWork {
			c.advanceKeyword()
		}
		c.expectEnd() // MariaDB: BEGIN NOT ATOMIC runs a block of statements
	case wordStart:
		c.statement.Kind = KindBegin
		c.advanceKeyword()
		if c.current.word == wordReplica {
			c.refuseAdministrative()
		} else if c.current.word != wordTransaction {
			c.refuseUnknown()
		}
	case wordCommit:
		c.statement.Kind = KindCommit
	case wordRollback:
		c.statement.Kind = KindRollback
		c.advanceKeyword()
		if c.current.word == wordWork {
			c.advanceKeyword()
		}
		if c.current.word == wordTo {
			c.statement.Kind = KindSavepoint
		}
	case wordSavepoint:
		c.statement.Kind = KindSavepoint
	case wordRelease:
		c.statement.Kind = KindSavepoint
		c.expectWord(wordSavepoint)
	case wordSet:
		c.setStatement()
	case wordUse:
		c.useStatement()
	case wordCall:
		c.pinned(KindCall, PinStoredCode)
	case wordLock, wordUnlock:
		c.lockStatement(first)
	case wordFlush:
		c.flushStatement()
	case wordPrepare:
		c.pinned(KindWrite, PinSQLPrepare)
	case wordHandler:
		c.pinned(KindRead, PinHandler)
	case wordGet:
		c.statement.Kind = KindRead
		c.statement.ReadsWarnings = true
		c.advanceKeyword()
		if c.current.word == wordCurrent {
			c.advanceKeyword()
		}
		if c.current.word != wordDiagnostics {
			c.refuseUnknown()
		}
	case wordLoad:
		c.advanceKeyword()
		switch c.current.word {
		case wordData:
			c.refuseFileAccess()
		case wordIndex:
			c.refuseAdministrative()
		default:
			c.refuseUnknown()
		}
	case wordAdministrative:
		c.refuseAdministrative()
	default:
		c.refuseUnknown()
	}
}

// tags: sql_scan
func (c *classifier) pinned(kind Kind, pin Pin) {
	c.statement.Kind = kind
	c.statement.Pin = pin
}

// tags: sql_scan
func (c *classifier) expectEnd() {
	if c.current.kind != tokenEnd {
		c.refuseUnknown()
	}
}

// tags: sql_scan
func (c *classifier) expectWord(word keyword) {
	c.advanceKeyword()
	if c.current.word != word {
		c.refuseUnknown()
	}
}

// tags: sql_scan
// advanceLocal skips the LOCAL or NO_WRITE_TO_BINLOG modifier.
func (c *classifier) advanceLocal() {
	c.advanceKeyword()
	if c.current.word == wordLocal || c.current.word == wordNoWriteToBinlog {
		c.advanceKeyword()
	}
}

// tags: sql_scan
// withStatement finds the statement behind the common table expressions: the
// first verb outside their parentheses, or a parenthesis right after one.
func (c *classifier) withStatement() {
	outside := c.depth
	for {
		c.advance()
		switch {
		case c.current.kind == tokenEnd:
			c.refuseUnknown()
			return
		case c.isSymbol('(') && c.depth == outside+1 && c.previous.kind == tokenSymbol && c.previous.symbol == ')':
			c.statement.Kind = KindRead
			return
		case c.depth != outside:
		case c.current.word == wordSelect || c.current.word == wordTable || c.current.word == wordValues:
			c.statement.Kind = KindRead
			return
		case c.current.word == wordModify:
			c.statement.Kind = KindWrite
			return
		}
	}
}

// tags: sql_scan
func (c *classifier) showStatement() {
	c.statement.Kind = KindRead
	c.advanceKeyword()
	switch c.current.word {
	case wordWarnings:
		c.statement.Kind = KindShowWarnings
	case wordErrors:
		c.statement.Kind = KindShowErrors
	case wordGrants, wordCreate:
		c.accounts = true
	case wordCount:
		for c.current.kind != tokenEnd && !c.isSymbol(')') {
			c.advance()
		}
		c.advanceKeyword()
		switch c.current.word {
		case wordWarnings:
			c.statement.Kind = KindShowWarningCount
		case wordErrors:
			c.statement.Kind = KindShowErrorCount
		default:
			c.refuseUnknown()
		}
	}
}

// tags: sql_scan
// analyzeStatement separates ANALYZE TABLE from the MariaDB form that runs a
// statement and reports how it went.
func (c *classifier) analyzeStatement() {
	c.advanceLocal()
	if c.current.word == wordFormat {
		c.advance() // =
		c.advance() // JSON
		c.advanceKeyword()
	}
	switch c.current.word {
	case wordTable, wordTables:
		c.statement.Kind = KindDDL
	case wordSelect, wordValues:
		c.statement.Kind = KindRead
	case wordModify:
		c.statement.Kind = KindWrite
	case wordWith:
		c.withStatement()
	default:
		c.refuseUnknown()
	}
}

// tags: sql_scan
func (c *classifier) useStatement() {
	c.advance()
	if !c.current.isName() {
		c.refuseUnknown()
		return
	}
	name := c.name(c.current)
	if c.current.kind == tokenQuotedName {
		quote := c.scanner.query[c.current.start : c.current.start+1]
		name = strings.ReplaceAll(name, quote+quote, quote)
	}
	c.statement.Kind = KindUse
	c.statement.Database = name
	c.advance()
	c.expectEnd()
}

// tags: sql_scan
func (c *classifier) lockStatement(verb keyword) {
	c.advanceKeyword()
	if word := c.current.word; word != wordTable && word != wordTables && word != wordInstance {
		c.refuseUnknown()
		return
	}
	if verb == wordLock {
		c.pinned(KindLockTables, PinTableLock)
	} else {
		c.statement.Kind = KindUnlockTables
	}
}

// tags: sql_scan
// flushStatement allows only the forms that lock tables for this connection.
func (c *classifier) flushStatement() {
	c.advanceLocal()
	if c.current.word == wordTable || c.current.word == wordTables {
		for c.current.kind != tokenEnd {
			c.advance()
			if c.current.word == wordLock && c.previous.word == wordRead || c.current.word == wordExport && c.previous.word == wordFor {
				c.pinned(KindLockTables, PinTableLock)
				return
			}
		}
	}
	c.refuseAdministrative()
}
