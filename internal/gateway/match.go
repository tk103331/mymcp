package gateway

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// Finding a tool by what the user wants done. A router that hands over every
// tool whose description holds a word fills the context with tools that do
// something else, so a tool is a match only when it has most of the words
// that count for it, and one of them is in its name.

// matchKeys is how many of the query's words a tool must have to be a
// match, in thirds.
const matchKeys = 3

// matchFull is how many matches come with their parameters, and matchMore how
// many more are named after them.
const (
	matchFull = 5
	matchMore = 15
)

// matchStop are words of a query that say nothing of what a tool does.
var matchStop = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "to": true, "for": true, "in": true, "on": true, "at": true,
	"by": true, "with": true, "and": true, "or": true, "from": true, "into": true, "is": true, "are": true, "be": true,
	"it": true, "its": true, "this": true, "that": true, "my": true, "me": true, "i": true, "you": true, "your": true,
	"some": true, "please": true, "tool": true, "tools": true, "can": true, "do": true, "how": true, "what": true,
	"use": true, "using": true, "get": true, "make": true, "run": true, "need": true, "want": true,
}

// matchStopRunes are characters of a query written without spaces between
// its words that say nothing of what a tool does: pronouns, particles and
// measure words.
var matchStopRunes = func() map[rune]bool {
	m := map[rune]bool{}
	for _, r := range "我你他她它们的了吗呢吧啊呀么个帮把给这那一をはがのにでとへも" {
		m[r] = true
	}
	return m
}()

// spaceless says whether a rune belongs to a script written without spaces
// between its words.
func spaceless(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// words splits a text into words: runs of letters and digits, and where a
// script written without spaces meets one that is not.
func words(text string) []string {
	var out []string
	var b strings.Builder
	withoutSpaces := false
	for _, r := range strings.ToLower(text) {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			if b.Len() > 0 {
				out = append(out, b.String())
				b.Reset()
			}
			continue
		}
		if b.Len() > 0 && spaceless(r) != withoutSpaces {
			out = append(out, b.String())
			b.Reset()
		}
		withoutSpaces = spaceless(r)
		b.WriteRune(r)
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}

// spacelessKeys are the key words of a word written without spaces: the
// word cut at the characters that say nothing, each piece one key word.
func spacelessKeys(word string) []string {
	var out []string
	for _, piece := range strings.FieldsFunc(word, func(r rune) bool { return matchStopRunes[r] }) {
		if runes := []rune(piece); len(runes) > 1 || unicode.Is(unicode.Han, runes[0]) {
			out = append(out, piece)
		}
	}
	return out
}

// keyWords are the words of a query that say what is wanted.
func keyWords(query string) []string {
	var out []string
	add := func(word string) {
		if !slices.Contains(out, word) {
			out = append(out, word)
		}
	}
	for _, word := range words(query) {
		if runes := []rune(word); len(runes) > 0 && spaceless(runes[0]) {
			for _, key := range spacelessKeys(word) {
				add(key)
			}
			continue
		}
		if matchStop[word] || len([]rune(word)) < 2 {
			continue
		}
		add(word)
	}
	return out
}

// phraseIn says whether a word written without spaces is in a text: a
// character is, and a longer one when at least half of its runs of two
// characters are.
func phraseIn(word, text string) bool {
	runes := []rune(word)
	if len(runes) == 1 {
		return strings.Contains(text, word)
	}
	found := 0
	for i := 0; i+1 < len(runes); i++ {
		if strings.Contains(text, string(runes[i:i+2])) {
			found++
		}
	}
	return found*2 >= len(runes)-1
}

// wordIn says whether a word is one of a text's words, the start of one of
// four letters or more, or the start of the word.
func wordIn(word string, textWords []string, text string) bool {
	if runes := []rune(word); len(runes) > 0 && spaceless(runes[0]) {
		return phraseIn(word, text)
	}
	if nonASCIILetter(word) {
		return strings.Contains(text, word)
	}
	for _, other := range textWords {
		if other == word ||
			(len([]rune(word)) >= 4 && strings.HasPrefix(other, word)) ||
			(len([]rune(other)) >= 4 && strings.HasPrefix(word, other)) {
			return true
		}
	}
	return false
}

// match is how well a tool matches a query: how many of the query's key
// words are in its name and how many more are only in its description.
type match struct {
	tool  toolView
	names int
	descs int
	keys  int
	exact bool
}

// matchOf is a tool's match for a query.
func matchOf(tool toolView, query string, keys []string) match {
	m := match{tool: tool}
	trimmed := strings.TrimSpace(query)
	m.exact = trimmed != "" && (strings.EqualFold(tool.name, trimmed) || strings.EqualFold(tool.tool, trimmed))
	name := strings.ToLower(tool.name + " " + tool.server)
	description := strings.ToLower(tool.description)
	nameWords, descriptionWords := words(name), words(description)
	own := nonASCIILetter(name) || nonASCIILetter(description)
	for _, key := range keys {
		if !own && nonASCIILetter(key) {
			// The tool is written in English: a query in another language
			// says nothing of it.
			continue
		}
		m.keys++
		switch {
		case wordIn(key, nameWords, name):
			m.names++
		case wordIn(key, descriptionWords, description):
			m.descs++
		}
	}
	return m
}

// clears says whether a match is a match at all: the query is the tool's
// name, or the tool has most of the key words that count for it, one of them
// in its name unless it has them all.
func (m match) clears() bool {
	if m.exact {
		return true
	}
	got := m.names + m.descs
	return m.keys > 0 && got*matchKeys >= m.keys*2 && (m.names > 0 || got == m.keys)
}

// score orders the matches: the query as a name first, then a word in the
// name counting three and one in the description.
func (m match) score() int {
	score := 3*m.names + m.descs
	if m.exact {
		score += 100
	}
	return score
}

// matchTools are the tools that match a query, best first.
func matchTools(tools []toolView, query string) []toolView {
	keys := keyWords(query)
	var found []match
	for _, tool := range tools {
		if m := matchOf(tool, query, keys); m.clears() {
			found = append(found, m)
		}
	}
	slices.SortStableFunc(found, func(a, b match) int { return cmp.Compare(b.score(), a.score()) })
	out := make([]toolView, len(found))
	for i, m := range found {
		out[i] = m.tool
	}
	return out
}

// nearTools are the tools whose names share a word with a name, best first:
// what a mistyped name may have meant.
func nearTools(tools []toolView, name string) []toolView {
	keys := keyWords(name)
	var found []match
	for _, tool := range tools {
		m := matchOf(tool, name, keys)
		m.descs = 0
		if m.names > 0 {
			found = append(found, m)
		}
	}
	slices.SortStableFunc(found, func(a, b match) int { return cmp.Compare(b.score(), a.score()) })
	out := make([]toolView, len(found))
	for i, m := range found {
		out[i] = m.tool
	}
	return out
}

// serverCounts says each server with how many tools it has and their names:
// what there is, said as what there is and not as a match.
func serverCounts(tools []toolView, max int) (string, bool) {
	var names []string
	byServer := map[string][]string{}
	for _, tool := range tools {
		if byServer[tool.server] == nil {
			names = append(names, tool.server)
		}
		byServer[tool.server] = append(byServer[tool.server], tool.tool)
	}
	say := func(most int) (string, bool) {
		all := true
		parts := make([]string, len(names))
		for i, name := range names {
			serverTools := byServer[name]
			count := fmt.Sprintf("%d tools", len(serverTools))
			if len(serverTools) == 1 {
				count = "1 tool"
			}
			listed := strings.Join(serverTools[:min(len(serverTools), most)], ", ")
			if len(serverTools) > most {
				listed += ", …"
				all = false
			}
			parts[i] = name + " (" + count + ": " + listed + ")"
		}
		return strings.Join(parts, "; "), all
	}
	if listed, all := say(len(tools)); len([]rune(listed)) <= max {
		return listed, all
	}
	return say(8)
}
