// Package shellquote provides POSIX shell quoting utilities.
package shellquote

import "strings"

const metacharacters = " \t\r\n\"'\\|&;$!(){}[]<>?*~#`"

// Quote returns s as a single shell-safe argument literal.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// Join renders args as a shell-safe argv suffix. Simple args stay readable.
func Join(args []string) string {
	parts := make([]string, 0, len(args))
	for _, arg := range args {
		switch {
		case arg == "":
			parts = append(parts, "''")
		case strings.ContainsAny(arg, metacharacters):
			parts = append(parts, Quote(arg))
		default:
			parts = append(parts, arg)
		}
	}
	return strings.Join(parts, " ")
}

// Split parses a shell-like command string into argv.
// It is intentionally minimal but round-trips the quoting produced by Quote/Join.
func Split(command string) []string {
	state := splitState{}
	var args []string
	for _, r := range command {
		if token, ok := state.consume(r); ok {
			args = append(args, token)
		}
	}
	if state.escaped {
		state.current.WriteRune('\\')
	}
	if token, ok := state.flush(); ok {
		args = append(args, token)
	}
	return args
}

type splitState struct {
	current     strings.Builder
	inSingle    bool
	inDouble    bool
	escaped     bool
	tokenActive bool
}

func (s *splitState) consume(r rune) (string, bool) {
	if s.escaped {
		s.current.WriteRune(r)
		s.escaped = false
		s.tokenActive = true
		return "", false
	}
	if s.inSingle {
		return s.consumeSingle(r)
	}
	if s.inDouble {
		return s.consumeDouble(r)
	}
	return s.consumeUnquoted(r)
}

func (s *splitState) consumeSingle(r rune) (string, bool) {
	if r == '\'' {
		s.inSingle = false
		return "", false
	}
	s.current.WriteRune(r)
	s.tokenActive = true
	return "", false
}

func (s *splitState) consumeDouble(r rune) (string, bool) {
	switch r {
	case '"':
		s.inDouble = false
	case '\\':
		s.escaped = true
		s.tokenActive = true
	default:
		s.current.WriteRune(r)
		s.tokenActive = true
	}
	return "", false
}

func (s *splitState) consumeUnquoted(r rune) (string, bool) {
	switch r {
	case '\'':
		s.inSingle = true
		s.tokenActive = true
	case '"':
		s.inDouble = true
		s.tokenActive = true
	case '\\':
		s.escaped = true
		s.tokenActive = true
	case ' ', '\t', '\n', '\r':
		return s.flush()
	default:
		s.current.WriteRune(r)
		s.tokenActive = true
	}
	return "", false
}

func (s *splitState) flush() (string, bool) {
	if !s.tokenActive && s.current.Len() == 0 {
		return "", false
	}
	token := s.current.String()
	s.current.Reset()
	s.tokenActive = false
	return token, true
}
