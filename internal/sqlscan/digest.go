package sqlscan

import (
	"bytes"
	"strings"
)

const (
	maxDigestBytes      = 1024
	maxDigestInputBytes = 64 << 10

	more = ", ..."
)

// Digest returns the shape of a statement: values become ?, repeated values and
// rows become "...", and comments disappear. It never contains text from a
// string or number in the statement, so it can be shown to operators.
// tags: sql_scan, slow_queries
func Digest(query string, options Options) string {
	d := digester{text: make([]byte, 0, min(len(query)+len(more), maxDigestBytes+64))}
	s := scanner{query: query, options: options, limit: everyVersion}
	for end := 0; ; {
		current := s.next()
		d.gap = current.start > end
		end = current.end
		switch current.kind {
		case tokenEnd:
			return string(bytes.TrimRight(d.text, "; "))
		case tokenMalformed, tokenAmbiguous:
			d.value()
			return d.cut()
		case tokenString, tokenNumber:
			d.value()
		case tokenSymbol:
			d.symbol(current.symbol)
		default:
			d.name(query[current.start:current.end], current)
		}
		if len(d.text) > maxDigestBytes || end > maxDigestInputBytes {
			return d.cut()
		}
	}
}

type digester struct {
	text   []byte
	groups []int // where each open parenthesis was written
	gap    bool  // the source has a space or comment before this token
	last   byte  // the last symbol, '?' after a value, 'a' after a name
	before byte  // the one before last
}

// tags: sql_scan, slow_queries
func (d *digester) write(text string, kind byte) {
	if d.last == ',' || d.gap && d.last != 0 && d.last != '(' && kind != ')' && kind != ',' {
		d.text = append(d.text, ' ')
	}
	d.text = append(d.text, text...)
	d.before, d.last = d.last, kind
}

// tags: sql_scan, slow_queries
func (d *digester) value() {
	if (d.last == '-' || d.last == '+') && strings.IndexByte("(,=<>", d.before) >= 0 && d.before != 0 {
		// The sign belongs to the value.
		d.text = bytes.TrimRight(d.text[:len(d.text)-1], " ")
		d.last = d.before
	}
	if d.last == ',' {
		list := d.text[:len(d.text)-1]
		if bytes.HasSuffix(list, []byte("?"+more)) {
			d.text, d.last = list, '?'
			return
		}
		if bytes.HasSuffix(list, []byte("?")) {
			d.text, d.last = append(list, more...), '?'
			return
		}
	}
	d.write("?", '?')
}

// tags: sql_scan, slow_queries
func (d *digester) name(text string, current token) {
	if current.kind == tokenWord && !current.afterDot && (isBitLiteral(text) || isConstant(text) && strings.IndexByte("(,=", d.last) >= 0 && d.last != 0) {
		d.value()
		return
	}
	d.write(text, 'a')
}

// tags: sql_scan, slow_queries
func (d *digester) symbol(symbol byte) {
	switch symbol {
	case '?':
		d.value()
		return
	case '(':
		d.write("(", '(')
		d.groups = append(d.groups, len(d.text)-1)
		return
	}
	d.write(string(rune(symbol)), symbol)
	if symbol != ')' || len(d.groups) == 0 {
		return
	}
	start := d.groups[len(d.groups)-1]
	d.groups = d.groups[:len(d.groups)-1]
	group, earlier := d.text[start:], d.text[:start]
	if list, ok := bytes.CutSuffix(earlier, []byte(more+", ")); ok && bytes.HasSuffix(list, group) {
		d.text = earlier[:len(earlier)-2]
	} else if list, ok := bytes.CutSuffix(earlier, []byte(", ")); ok && bytes.HasSuffix(list, group) {
		d.text = append(list, more...)
	}
}

// cut ends the digest of a long statement. Statements that differ only in how
// many rows they have must still get the same digest.
// tags: sql_scan, slow_queries
func (d *digester) cut() string {
	if rows := bytes.LastIndex(d.text, []byte(")"+more)); rows > 0 {
		return string(d.text[:rows+1]) + more
	}
	text := strings.ToValidUTF8(string(d.text[:min(len(d.text), maxDigestBytes)]), "")
	return strings.TrimSuffix(text, more) + " ..."
}

// tags: sql_scan
func isConstant(word string) bool {
	switch len(word) {
	case 4:
		return strings.EqualFold(word, "null") || strings.EqualFold(word, "true")
	case 5:
		return strings.EqualFold(word, "false")
	case 7:
		return strings.EqualFold(word, "default")
	}
	return false
}

// isBitLiteral recognizes 0xFF and 0b01, which the scanner reads as names.
// tags: sql_scan
func isBitLiteral(word string) bool {
	if len(word) < 3 || word[0] != '0' {
		return false
	}
	digits := "01"
	if word[1] == 'x' {
		digits = "0123456789abcdefABCDEF"
	} else if word[1] != 'b' {
		return false
	}
	return strings.Trim(word[2:], digits) == ""
}
