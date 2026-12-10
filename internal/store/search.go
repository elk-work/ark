package store

import "strings"

// quoteHyphenatedTerms treats hyphens within bare terms as phrase punctuation.
// Leave FTS5 syntax (operators, column filters, prefixes and quoted strings)
// intact; in particular, a leading '-' can exclude a column from a filter.
func quoteHyphenatedTerms(query string) string {
	runes := []rune(query)
	var out strings.Builder
	for i := 0; i < len(runes); {
		start := i
		if runes[i] == '"' {
			i++
			for i < len(runes) {
				if runes[i] == '"' {
					i++
					if i < len(runes) && runes[i] == '"' {
						i++
						continue
					}
					break
				}
				i++
			}
			out.WriteString(string(runes[start:i]))
		} else if ftsBarewordRune(runes[i]) {
			i++
			for i < len(runes) && (ftsBarewordRune(runes[i]) || runes[i] == '-') {
				i++
			}
			term := string(runes[start:i])
			if strings.ContainsRune(term, '-') {
				out.WriteByte('"')
			}
			out.WriteString(term)
			if strings.ContainsRune(term, '-') {
				out.WriteByte('"')
			}
		} else {
			out.WriteRune(runes[i])
			i++
		}
	}
	return out.String()
}

func ftsBarewordRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '\x1a' || r >= '\u0080'
}
