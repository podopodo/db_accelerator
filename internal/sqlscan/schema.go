package sqlscan

// program follows the body of a stored program. The server stores the body and
// does not run it, so only its end matters.
type program struct {
	body     bool
	blocks   int  // open BEGIN and CASE blocks
	blockEnd bool // the previous token is END
	flow     bool // IF, LOOP, REPEAT, WHILE or FOR was seen before a semicolon outside blocks
	ended    bool // a semicolon outside blocks was seen
	trailing bool // and more text follows it
}

// tags: sql_scan
// schemaStatement handles CREATE, ALTER and DROP. It reads modifiers such as OR
// REPLACE, DEFINER and ALGORITHM up to the kind of object.
func (c *classifier) schemaStatement(verb keyword) {
	c.statement.Kind = KindDDL
	c.advanceKeyword()
	if verb == wordCreate && c.current.word == wordOr {
		c.advanceKeyword() // REPLACE
		c.advanceKeyword()
	}
	switch {
	case c.current.word == wordTemporary:
		c.statement.Pin = PinTemporaryTable
		return
	case verb == wordDrop && c.current.word == wordPrepare:
		c.pinned(KindWrite, PinSQLPrepare)
		return
	}
	for c.current.kind != tokenEnd {
		switch c.current.word {
		case wordDefiner:
			c.definer()
			continue
		case wordAccount:
			c.accounts = true
			return
		case wordProgram:
			c.program.body = verb == wordCreate
			return
		case wordEvent:
			for verb != wordDrop && c.current.kind != tokenEnd && c.current.word != wordDo {
				c.advance()
			}
			c.program.body = c.current.word == wordDo
			return
		case wordTable, wordView, wordIndex, wordSchemaObject:
			return
		}
		c.advanceKeyword()
	}
}

// tags: sql_scan
// definer moves past DEFINER = user@host.
func (c *classifier) definer() {
	c.advance()
	if !c.isSymbol('=') {
		return
	}
	c.advance() // user
	c.accounts = true
	c.advance() // host, when there is one
	c.accounts = false
	if c.current.kind == tokenUserVariable {
		c.advance()
	}
}

// tags: sql_scan
// programToken tracks blocks to tell a semicolon inside the body from one that
// ends the statement. A body without BEGIN can still contain semicolons when it
// is a single IF or loop, which only its END IF or END LOOP proves.
func (c *classifier) programToken() {
	p := &c.program
	if c.current.kind == tokenMalformed || c.current.kind == tokenAmbiguous {
		c.refuseToken()
		return
	}
	word := c.current.word
	if p.blockEnd {
		p.blockEnd = false
		if word == wordFlow || word == wordFor {
			if p.blocks == 0 && p.flow {
				p.ended, p.trailing = false, false
			}
			return
		}
		p.blocks = max(0, p.blocks-1)
		if word == wordCase {
			return
		}
	}
	if c.current.kind == tokenEnd {
		return
	}
	if p.ended {
		p.trailing = true
	}
	switch {
	case word == wordBegin || word == wordCase:
		p.blocks++
	case word == wordEnd:
		p.blockEnd = true
	case word == wordFlow || word == wordFor:
		p.flow = p.flow || !p.ended
	case c.isSymbol(';') && p.blocks == 0:
		p.ended = true
	}
}
