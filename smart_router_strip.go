package traefikllmgateway

import (
	"fmt"
	"strings"
)

const (
	maxAskStripTags    = 16
	maxAskStripTagName = 64
)

// compileAskStripTags validates the tag names of askStripTags.
func compileAskStripTags(router string, tags []string) ([]string, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	if len(tags) > maxAskStripTags {
		return nil, fmt.Errorf("llmgateway: smartRouters: router %q: askStripTags allows at most %d tags, got %d", router, maxAskStripTags, len(tags))
	}
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		if !validAskStripTag(tag) {
			return nil, fmt.Errorf("llmgateway: smartRouters: router %q: askStripTags entry %q is not a tag name (letters, digits, '-', '_' or ':', starting with a letter)", router, tag)
		}
		out = append(out, tag)
	}
	return out, nil
}

func validAskStripTag(tag string) bool {
	if tag == "" || len(tag) > maxAskStripTagName {
		return false
	}
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if i == 0 && !letter {
			return false
		}
		digit := c >= '0' && c <= '9'
		if !letter && !digit && c != '-' && c != '_' && c != ':' {
			return false
		}
	}
	return true
}

// smartStripTags removes every complete <tag ...>...</tag> block of the listed tags.
// An opening tag with no closing tag stays, so text the user wrote is never cut off.
// A whole-text result that holds only white space becomes empty.
func smartStripTags(text string, tags []string) string {
	stripped := text
	for _, tag := range tags {
		stripped = stripTagBlocks(stripped, tag)
	}
	if stripped != text && strings.TrimSpace(stripped) == "" {
		return ""
	}
	return stripped
}

func stripTagBlocks(text, tag string) string {
	open, closing := "<"+tag, "</"+tag+">"
	var b strings.Builder
	rest := text
	removed := false
	for {
		i := indexTagOpen(rest, open)
		if i < 0 {
			break
		}
		j := strings.Index(rest[i:], closing)
		if j < 0 {
			break
		}
		b.WriteString(rest[:i])
		rest = rest[i+j+len(closing):]
		// Drop the line break that ends the block, so the text after it is exactly what the user wrote.
		rest = strings.TrimPrefix(strings.TrimPrefix(rest, "\r"), "\n")
		removed = true
	}
	if !removed {
		return text
	}
	b.WriteString(rest)
	return b.String()
}

// indexTagOpen finds open followed by '>', '/' or white space, so <tag-x> does not match <tag>.
func indexTagOpen(s, open string) int {
	from := 0
	for {
		i := strings.Index(s[from:], open)
		if i < 0 {
			return -1
		}
		i += from
		end := i + len(open)
		if end >= len(s) {
			return -1
		}
		switch s[end] {
		case '>', '/', ' ', '\t', '\n', '\r':
			return i
		}
		from = end
	}
}
