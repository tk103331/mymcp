package gateway

import (
	"fmt"
	"strings"
	"unicode"
)

// The router says what it serves. A client that shows its instructions, or
// the description of the tools it is given, learns from that line alone
// which servers are behind the endpoint and what each one is for.

// describeMax is how many characters the description may have. It is half
// of what Claude Code keeps for a server's instructions.
const describeMax = 2000

// describeClauseMax is how many characters of one server's description are
// kept in the summary line.
const describeClauseMax = 250

// toolView is one tool as the router describes it.
type toolView struct {
	name        string // the name the router gives it
	server      string // the server it is on
	tool        string // the name the server gives it
	description string
	schema      any
}

// serverView is one server as the router describes it.
type serverView struct {
	name  string
	about string // what the server is for
	tools []toolView
}

// firstClause is a text's first sentence, on one line.
func firstClause(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	text = strings.ReplaceAll(text, "\r", " ")
	text = strings.ReplaceAll(text, "\n", " ")
	text = strings.Join(strings.Fields(text), " ")
	for _, end := range []string{". ", "! ", "? ", "; ", ": "} {
		if i := strings.Index(text, end); i > 0 {
			return strings.TrimSpace(text[:i])
		}
	}
	return text
}

// cutWords cuts a text at a word to n characters, so a cut never leaves half
// a word behind.
func cutWords(text string, n int) string {
	if n <= 0 || len([]rune(text)) <= n {
		return text
	}
	runes := []rune(text)
	if n <= 3 {
		return string(runes[:n])
	}
	cut := string(runes[:n])
	if i := strings.LastIndexAny(cut, " ,.;:!?/"); i > n/2 {
		return strings.TrimSpace(cut[:i])
	}
	return strings.TrimSpace(cut)
}

// describeSummary is the one line that says which servers are behind the
// endpoint and what each one is for.
func describeSummary(views []serverView) string {
	if len(views) == 0 {
		return ""
	}
	parts := make([]string, 0, len(views))
	for _, view := range views {
		about := view.about
		if about == "" {
			about = fmt.Sprintf("%d tools", len(view.tools))
		} else {
			about = cutWords(about, describeClauseMax)
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", view.name, about))
	}
	line := strings.Join(parts, ", ")
	if len([]rune(line)) > describeMax {
		// Too many servers to name: keep as many as fit and count the rest.
		kept := make([]string, 0, len(parts))
		length := 0
		for i, part := range parts {
			size := len([]rune(part)) + 2
			if length+size > describeMax-20 {
				kept = append(kept, fmt.Sprintf("and %d more", len(parts)-i))
				break
			}
			kept = append(kept, part)
			length += size
		}
		line = strings.Join(kept, ", ")
	}
	return line
}

// describeDetails says each server, what it is for and which tools it has.
func describeDetails(views []serverView, max int) string {
	var b strings.Builder
	for _, view := range views {
		if max > 0 && len([]rune(b.String())) >= max {
			break
		}
		b.WriteString("- " + view.name)
		if view.about != "" {
			b.WriteString(": " + view.about)
		}
		if len(view.tools) == 0 {
			b.WriteString("\n")
			continue
		}
		b.WriteString(". Tools: ")
		names := make([]string, 0, len(view.tools))
		for _, tool := range view.tools {
			names = append(names, tool.tool)
		}
		line := strings.Join(names, ", ")
		if max > 0 {
			used := len([]rune(b.String()))
			if used+len([]rune(line)) > max {
				room := max - used
				if room > 40 {
					line = cutWords(line, room) + ", …"
				} else {
					line = "…"
				}
			}
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// describeInstructions is what the gateway tells a client that asks what is
// behind the endpoint.
func describeInstructions(profile, description string, views []serverView, onDemand bool) string {
	summary := describeSummary(views)
	head := "Tools of " + profile
	if description != "" {
		head += " (" + strings.TrimSpace(description) + ")"
	}
	if summary != "" {
		head += ": " + summary
	}
	details := describeDetails(views, describeMax)
	body := head
	if details != "" {
		body += "\n\n" + details
	}
	if onDemand {
		body += "\n\nIts tools are given on demand: " + findToolName +
			" gives a tool's description and parameters, and " + callToolName + " runs it by name."
	}
	if len([]rune(body)) > describeMax {
		body = cutWords(body, describeMax)
	}
	return body
}

// describeToolLine is one tool, named and said what it does.
func describeToolLine(tool toolView) string {
	line := "- " + tool.name
	if clause := firstClause(tool.description); clause != "" {
		line += ": " + clause
	}
	return line
}

// describeToolLines names tools, one a line.
func describeToolLines(tools []toolView) string {
	lines := make([]string, 0, len(tools))
	for _, tool := range tools {
		lines = append(lines, describeToolLine(tool))
	}
	return strings.Join(lines, "\n")
}

// nonASCIILetter says whether a text has a letter outside ASCII.
func nonASCIILetter(text string) bool {
	return strings.IndexFunc(text, func(r rune) bool {
		return r > unicode.MaxASCII && unicode.IsLetter(r)
	}) >= 0
}
