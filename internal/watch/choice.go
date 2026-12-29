package watch

import "strings"

// AsksForChoice recognizes visible questions and standalone approval stops in
// a completed reply. Examples in quoted lines and fenced code are not prompts.
func AsksForChoice(reply string) bool {
	var fence string
	for line := range strings.SplitSeq(reply, "\n") {
		line = strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(line, fence) {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fence = line[:3]
			continue
		}
		if strings.HasPrefix(line, ">") {
			continue
		}
		line = strings.TrimRight(line, "*_ ")
		if strings.HasSuffix(line, "?") {
			return true
		}
		switch strings.ToLower(strings.Trim(line, "*`_ ")) {
		case "awaiting implement.", "awaiting package or rel.", "awaiting package.", "awaiting release.", "awaiting rel.":
			return true
		}
	}
	return false
}
