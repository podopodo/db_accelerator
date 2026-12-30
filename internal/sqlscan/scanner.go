package sqlscan

type tokenKind uint8

const (
	tokenEnd        tokenKind = iota
	tokenWord                 // keyword or unquoted identifier
	tokenQuotedName           // `x`, and "x" with ANSI_QUOTES
	tokenString               // 'x', and "x" without ANSI_QUOTES
	tokenNumber
	tokenUserVariable   // @x, @'x' and the host part of user@host
	tokenSystemVariable // @@x; a following .x is separate
	tokenSymbol         // one character, also the ? placeholder
	tokenMalformed      // unterminated string, comment or name
	tokenAmbiguous      // its meaning depends on the client character set
)

// token is nested so that no level has more than four fields. Only then does Go
// keep it in registers, which makes a scan about a third faster.
type token struct {
	tokenClass
	start int
	end   int
}

type tokenClass struct {
	kind     tokenKind
	symbol   byte    // tokenSymbol
	word     keyword // tokenWord; a name after a dot is never a keyword. wordNonASCII also for variables
	afterDot bool    // the name is qualified by the previous one
}

const (
	characterOther = iota
	characterSpace
	characterName
	characterDigit
)

var characters = func() (table [256]uint8) {
	for value := range table {
		switch {
		case value == ' ' || value >= '\t' && value <= '\r':
			table[value] = characterSpace
		case value >= '0' && value <= '9':
			table[value] = characterDigit
		case value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value == '_' || value == '$' || value >= 0x80:
			table[value] = characterName
		}
	}
	return table
}()

const (
	noVersion       = -1     // run no executable comment
	everyVersion    = 999999 // run every executable comment
	maximumVersions = 8
)

// scanner splits SQL text into tokens the way the server does. Executable
// comments with a version up to limit are read as SQL, later ones are skipped.
type scanner struct {
	query      string
	position   int
	options    Options
	limit      int32
	afterDot   bool
	executable bool // inside an executable comment
	versions   versionSet
}

// versionSet holds the distinct versions of executable comments. count is
// maximumVersions+1 when there were more.
type versionSet struct {
	values [maximumVersions]int32
	count  int
}

// tags: sql_scan
func (v *versionSet) add(version int32) {
	if v.count > maximumVersions {
		return
	}
	for _, seen := range v.values[:v.count] {
		if seen == version {
			return
		}
	}
	if v.count < maximumVersions {
		v.values[v.count] = version
	}
	v.count++
}

// tags: sql_scan
func (s *scanner) next() token {
	query := s.query
	for s.position < len(query) {
		start := s.position
		current := query[start]
		switch characters[current] {
		case characterSpace:
			s.position++
			continue
		case characterName:
			// These two bytes are a space in some single-byte character sets
			// and cannot start a character in UTF-8.
			if current == 0xa0 || current == 0xff {
				s.position++
				continue
			}
			return s.name(start)
		case characterDigit:
			if s.afterDot {
				return s.name(start)
			}
			return s.number(start)
		}
		following := byte(0)
		if start+1 < len(query) {
			following = query[start+1]
		}
		switch current {
		case '\'':
			return s.quoted(tokenString, start, start, !s.options.NoBackslashEscapes)
		case '"':
			if s.options.ANSIQuotes {
				return s.quoted(tokenQuotedName, start, start, false)
			}
			return s.quoted(tokenString, start, start, !s.options.NoBackslashEscapes)
		case '`':
			return s.quoted(tokenQuotedName, start, start, false)
		case '#':
			s.skipLine()
			continue
		case '-':
			if following == '-' {
				if start+2 == len(query) || query[start+2] <= ' ' || query[start+2] == 0x7f {
					s.skipLine()
					continue
				}
				if query[start+2] >= 0x80 {
					return s.token(tokenAmbiguous, start, len(query))
				}
			}
		case '/':
			if following == '*' {
				if !s.comment() {
					return s.token(tokenMalformed, start, len(query))
				}
				continue
			}
		case '*':
			if following == '/' && s.executable {
				s.executable = false
				s.position += 2
				continue
			}
		case '.':
			if characters[following] == characterDigit && !s.closesName(start) {
				return s.number(start)
			}
			s.position++
			s.afterDot = true
			return token{tokenClass{kind: tokenSymbol, symbol: '.'}, start, start + 1}
		case '@':
			return s.variable(start, following)
		}
		result := s.token(tokenSymbol, start, start+1)
		result.symbol = current
		return result
	}
	if s.executable {
		return s.token(tokenMalformed, len(query), len(query))
	}
	return token{tokenClass{kind: tokenEnd}, len(query), len(query)}
}

// tags: sql_scan
func (s *scanner) token(kind tokenKind, start, end int) token {
	afterDot := s.afterDot
	s.position = end
	s.afterDot = false
	return token{tokenClass{kind: kind, afterDot: afterDot}, start, end}
}

// tags: sql_scan
func (s *scanner) skipLine() {
	for s.position < len(s.query) && s.query[s.position] != '\n' {
		s.position++
	}
}

// tags: sql_scan
// closesName reports whether the dot at index directly follows a name. Then it
// is a separator, not the start of a number such as .5.
func (s *scanner) closesName(index int) bool {
	return index > 0 && (characters[s.query[index-1]] >= characterName || s.query[index-1] == '`')
}

// tags: sql_scan
func (s *scanner) name(start int) token {
	query := s.query
	all := byte(0)
	end := start
	for end < len(query) && characters[query[end]] >= characterName {
		all |= query[end]
		end++
	}
	result := s.token(tokenWord, start, end)
	if all >= 0x80 {
		result.word = wordNonASCII
	} else if !result.afterDot {
		result.word = lookupKeyword(query[start:end])
	}
	return result
}

// tags: sql_scan
// number ends where the server ends it: 1.INTO and 1e5INTO are a number and a
// keyword, but 1INTO is a name.
func (s *scanner) number(start int) token {
	query := s.query
	end := s.digits(start)
	fraction := end < len(query) && query[end] == '.'
	if fraction {
		end = s.digits(end + 1)
	}
	if end < len(query) && lowerASCII(query[end]) == 'e' {
		exponent := end + 1
		if exponent < len(query) && (query[exponent] == '+' || query[exponent] == '-') {
			exponent++
		}
		if last := s.digits(exponent); last > exponent {
			return s.token(tokenNumber, start, last)
		}
	}
	if !fraction && end < len(query) && characters[query[end]] >= characterName {
		return s.name(start)
	}
	return s.token(tokenNumber, start, end)
}

// tags: sql_scan
func (s *scanner) digits(index int) int {
	for index < len(s.query) && characters[s.query[index]] == characterDigit {
		index++
	}
	return index
}

// tags: sql_scan
// quoted reads a string or name whose opening quote is at open. The token can
// start earlier, at the @ of a variable.
func (s *scanner) quoted(kind tokenKind, start, open int, escapes bool) token {
	query := s.query
	quote := query[open]
	for index := open + 1; index < len(query); index++ {
		switch query[index] {
		case '\\':
			if escapes {
				index++
			}
		case quote:
			if index+1 < len(query) && query[index+1] == quote {
				index++
				continue
			}
			return s.token(kind, start, index+1)
		}
	}
	return s.token(tokenMalformed, start, len(query))
}

// tags: sql_scan
func (s *scanner) variable(start int, following byte) token {
	kind, name := tokenUserVariable, start+1
	if following == '@' {
		kind, name = tokenSystemVariable, start+2
	}
	if name < len(s.query) {
		switch quote := s.query[name]; {
		case quote == '`':
			return s.quoted(kind, start, name, false)
		case kind == tokenUserVariable && quote == '\'':
			return s.quoted(kind, start, name, !s.options.NoBackslashEscapes)
		case kind == tokenUserVariable && quote == '"':
			return s.quoted(kind, start, name, !s.options.NoBackslashEscapes && !s.options.ANSIQuotes)
		}
	}
	all := byte(0)
	end := name
	for end < len(s.query) && (characters[s.query[end]] >= characterName || kind == tokenUserVariable && s.query[end] == '.') {
		all |= s.query[end]
		end++
	}
	result := s.token(kind, start, end)
	if all >= 0x80 {
		result.word = wordNonASCII
	}
	return result
}

// tags: sql_scan
// comment moves past a comment, or past the opening of an executable comment
// that this reading runs. It returns false when the comment never ends.
func (s *scanner) comment() bool {
	content := s.position + 2
	switch {
	case s.has(content, '!'):
		return s.executableComment(content+1, s.options.MariaDB)
	case s.options.MariaDB && s.has(content, 'M') && s.has(content+1, '!'):
		return s.executableComment(content+2, false)
	}
	s.position = content
	return s.skipComment(false)
}

// tags: sql_scan
// executableComment handles /*! and /*M! comments. MariaDB never runs a /*!
// comment written for MySQL 5.7 to 9.99.
func (s *scanner) executableComment(content int, skipsMySQL bool) bool {
	version, content := s.version(content)
	runs := version <= s.limit
	if skipsMySQL && version >= 50700 && version <= 99999 {
		runs = false
	} else if version != everyVersion {
		s.versions.add(version)
	}
	if runs && version != everyVersion {
		s.position = content
		s.executable = true
		return true
	}
	s.position = content
	return s.skipComment(true)
}

// tags: sql_scan
// version reads the five or six digits after the exclamation mark. MySQL reads
// a sixth digit only when whitespace follows it, MariaDB always.
func (s *scanner) version(start int) (version int32, content int) {
	digits := s.digits(start) - start
	switch {
	case digits < 5:
		return 0, start
	case digits >= 6 && (s.options.MariaDB || start+6 < len(s.query) && characters[s.query[start+6]] == characterSpace):
		digits = 6
	default:
		digits = 5
	}
	for index := start; index < start+digits; index++ {
		version = version*10 + int32(s.query[index]-'0')
	}
	return version, start + digits
}

// tags: sql_scan
// skipComment moves behind the closing mark. A skipped executable comment may
// contain one level of ordinary comments.
func (s *scanner) skipComment(nested bool) bool {
	inner := false
	for index := s.position; index+1 < len(s.query); index++ {
		switch {
		case s.query[index] == '*' && s.query[index+1] == '/':
			if !inner {
				s.position = index + 2
				return true
			}
			inner = false
			index++
		case nested && !inner && s.query[index] == '/' && s.query[index+1] == '*':
			inner = true
			index++
		}
	}
	return false
}

// tags: sql_scan
func (s *scanner) has(index int, value byte) bool {
	return index < len(s.query) && s.query[index] == value
}
