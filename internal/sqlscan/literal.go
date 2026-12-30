package sqlscan

import "strings"

type literalKind uint8

const (
	notLiteral     literalKind = iota
	literalNumber              // text is the number without a plus sign
	literalString              // text is the content between the quotes
	literalWord                // text is an unquoted name, which the server reads as a string
	literalKeyword             // text is upper case: DEFAULT ON OFF TRUE FALSE NULL
)

type literal struct {
	kind literalKind
	text string
}

// tags: sql_scan
// literal reads one value and moves to the token behind it. Anything that is
// not a single plain value up to the next comma or the end is notLiteral.
func (c *classifier) literal() literal {
	sign := ""
	if c.isSymbol('-') || c.isSymbol('+') {
		if c.isSymbol('-') {
			sign = "-"
		}
		c.advance()
		if c.current.kind != tokenNumber {
			return literal{}
		}
	}
	value := literal{text: c.text(c.current)}
	switch c.current.kind {
	case tokenNumber:
		value.kind, value.text = literalNumber, sign+value.text
	case tokenString, tokenQuotedName:
		value.text = value.text[1 : len(value.text)-1]
		if isPlainText(value.text) {
			value.kind = literalString
		}
	case tokenWord:
		switch c.current.word {
		case wordCurrentValue:
		case wordDefault, wordConstant:
			value.kind, value.text = literalKeyword, strings.ToUpper(value.text)
		default:
			if isPlainName(value.text) {
				value.kind = literalWord
			}
		}
	}
	c.advance()
	if c.current.kind != tokenEnd && !c.isSymbol(',') {
		return literal{}
	}
	return value
}

// tags: sql_scan
func (l literal) sql() string {
	if l.kind == literalString {
		return "'" + l.text + "'"
	}
	return l.text
}

// tags: sql_scan
// boolean returns "0", "1" or, for anything else, an empty string.
func (l literal) boolean() string {
	switch strings.ToLower(l.text) {
	case "0", "off", "false":
		return "0"
	case "1", "on", "true":
		return "1"
	}
	return ""
}

// tags: sql_scan
// charset returns the canonical form of a character set or collation name. A
// quoted word such as 'default' stays quoted because it means something else
// without quotes.
func (l literal) charset() string {
	if l.kind != literalString && l.kind != literalWord {
		return l.sql()
	}
	name := strings.ToLower(l.text)
	if isPlainName(name) && lookupKeyword(name) == wordNone {
		return name
	}
	return "'" + name + "'"
}

// tags: sql_scan
// isPlainName accepts ASCII names that mean the same without quotes. A name can
// start with a digit, but without quotes it may read as a number.
func isPlainName(name string) bool {
	for index := range len(name) {
		if characters[name[index]] < characterName || name[index] >= 0x80 || name[index] == '$' {
			return false
		}
	}
	return name != "" && characters[name[0]] == characterName
}

// tags: sql_scan
// isPlainText rejects content that needs escapes or that depends on the client
// character set.
func isPlainText(text string) bool {
	for index := range len(text) {
		switch value := text[index]; {
		case value == '\\' || value == '\'' || value == '"' || value == '`' || value >= 0x80:
			return false
		}
	}
	return true
}

// tags: sql_scan
// namesAssignment reads NAMES charset [COLLATE collation].
func (c *classifier) namesAssignment() {
	c.advance()
	sql, ok := c.charsetName()
	if !ok {
		return
	}
	sql = "NAMES " + sql
	if c.current.word == wordCollate {
		c.advance()
		collation, ok := c.charsetName()
		if !ok {
			return
		}
		sql += " COLLATE " + collation
	}
	if c.current.kind != tokenEnd && !c.isSymbol(',') {
		c.refuseUnknown()
		return
	}
	c.statement.Settings = append(c.statement.Settings, Setting{Key: "names", SQL: sql})
}

// tags: sql_scan
// characterSetAssignment reads CHARACTER SET charset. It cannot be replayed: it
// copies the connection collation from the database selected at that moment.
func (c *classifier) characterSetAssignment() {
	c.advance()
	if _, ok := c.charsetName(); !ok {
		return
	}
	if c.current.kind != tokenEnd && !c.isSymbol(',') {
		c.refuseUnknown()
		return
	}
	c.settings.pinned = true
}

// tags: sql_scan
// charsetName reads a character set or collation name.
func (c *classifier) charsetName() (string, bool) {
	value := literal{text: c.text(c.current)}
	switch c.current.kind {
	case tokenWord:
		value.kind = literalWord
		if c.current.word == wordDefault {
			value.kind, value.text = literalKeyword, "DEFAULT"
		}
	case tokenString, tokenQuotedName:
		value.kind, value.text = literalString, value.text[1:len(value.text)-1]
	default:
		c.refuseUnknown()
		return "", false
	}
	if isUnsafeCharset(value.text) || !isPlainText(value.text) {
		c.refuseCharset()
		return "", false
	}
	c.advance()
	return value.charset(), true
}

// tags: sql_scan
// safeClientCharset checks a value for character_set_client. The server also
// accepts a number or an expression, and either can hide an unsafe name. A
// variable is accepted because mysqldump files restore the old value from one.
func (c *classifier) safeClientCharset(first token, value literal) bool {
	switch {
	case first.kind == tokenUserVariable || first.kind == tokenSystemVariable:
		return true
	case value.kind == notLiteral || value.kind == literalNumber || isUnsafeCharset(value.text):
		c.refuseCharset()
		return false
	}
	return true
}

// tags: sql_scan
func (c *classifier) refuseCharset() {
	c.refuse(RefusedCharset, "this client character set cannot be scanned safely; use utf8mb4")
}

// tags: sql_scan
// isUnsafeCharset names the character sets where the second byte of a character
// can be a backslash or a backtick. The servers do not accept other such
// character sets from clients.
func isUnsafeCharset(name string) bool {
	switch strings.ToLower(name) {
	case "gbk", "gb18030", "big5", "sjis", "cp932":
		return true
	}
	return false
}
