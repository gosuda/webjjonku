package catalog

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"unicode"

	"gosuda.org/webjjonku/internal/settings"
)

// Points for a query that names an entry, and for one word that matches a part of it.
const (
	sameName   = 1000
	nameStart  = 300
	nameInside = 150

	inWords = 4
	inLabel = 3
	inHelp  = 1
)

type indexed struct {
	names              []string // lower-case label in both languages, CLI name, ID
	words, label, help []string
	phrases            []string
}

var index = func() []indexed {
	out := make([]indexed, len(entries))
	for i, e := range entries {
		x := indexed{
			names: []string{strings.ToLower(e.Label), strings.ToLower(korean[e.Label]), strings.ToLower(e.ID)},
			label: append(split(e.Label), split(korean[e.Label])...),
			help:  append(split(e.Help), split(korean[e.Help])...),
			words: split(e.Words),
		}
		if s, ok := settings.ByID(e.ID); ok && s.CLI != "" {
			x.names = append(x.names, s.CLI, "config "+s.CLI, "webjjonku config "+s.CLI)
		}
		for phrase := range strings.SplitSeq(strings.ToLower(e.Words), ",") {
			x.phrases = append(x.phrases, strings.TrimSpace(phrase))
		}
		out[i] = x
	}
	return out
}()

// Search returns the entries that fit a query, best first. The query can be a name in
// either language, a CLI name, a config.json path, or a description of a need.
func Search(query string) []Entry {
	query = strings.Join(strings.Fields(strings.ToLower(query)), " ")
	if query == "" {
		return nil
	}
	scores := make([]float64, len(entries))
	for i, x := range index {
		scores[i] = x.name(query)
	}
	for _, word := range split(query) {
		points := make([]float64, len(entries))
		matched := 0
		for i, x := range index {
			if points[i] = x.word(word); points[i] > 0 {
				matched++
			}
		}
		// A word that fits many entries says little about the right one.
		weight := math.Log(1 + float64(len(entries))/float64(max(matched, 1)))
		for i := range points {
			scores[i] += points[i] * weight
		}
	}

	var hits []int
	for i, score := range scores {
		if score > 0 {
			hits = append(hits, i)
		}
	}
	slices.SortStableFunc(hits, func(a, b int) int { return cmp.Compare(scores[b], scores[a]) })
	out := make([]Entry, len(hits))
	for i, hit := range hits {
		out[i] = entries[hit]
	}
	return out
}

func (x indexed) name(query string) float64 {
	best := 0.0
	for _, name := range x.names {
		switch {
		case name == "":
		case name == query:
			return sameName
		case strings.HasPrefix(name, query):
			best = max(best, nameStart)
		case len(query) > 2 && strings.Contains(name, query):
			best = max(best, nameInside)
		}
	}
	for _, phrase := range x.phrases {
		if strings.Contains(phrase, " ") && strings.Contains(query, phrase) {
			best = max(best, nameInside/10)
		}
	}
	return best
}

func (x indexed) word(word string) float64 {
	return max(inWords*fit(word, x.words), inLabel*fit(word, x.label), inHelp*fit(word, x.help))
}

// fit is 1 for the same word, less for a related one, and 0 for none.
func fit(word string, in []string) float64 {
	best := 0.0
	for _, w := range in {
		switch {
		case w == word:
			return 1
		case related(word, w):
			best = 0.8
		}
	}
	return best
}

// related accepts another form of the same word: "deleting" and "delete", or a Korean
// word with a particle or an ending.
func related(a, b string) bool {
	if isHangul(a) != isHangul(b) {
		return false
	}
	if isHangul(a) {
		short, long := a, b
		if len(short) > len(long) {
			short, long = long, short
		}
		return len([]rune(short)) >= 2 && strings.HasPrefix(long, short)
	}
	a, b = stem(a), stem(b)
	return a == b || (len(a) >= 4 && strings.HasPrefix(b, a)) || (len(b) >= 4 && strings.HasPrefix(a, b))
}

func stem(w string) string {
	for _, end := range []string{"ing", "ed", "es", "s", "e"} {
		if short, ok := strings.CutSuffix(w, end); ok && len(short) >= 3 {
			return short
		}
	}
	return w
}

func isHangul(w string) bool {
	return strings.ContainsFunc(w, func(r rune) bool { return unicode.Is(unicode.Hangul, r) })
}

// fillers say nothing about the need.
var fillers = map[string]bool{
	"the": true, "a": true, "an": true, "my": true, "it": true, "to": true, "from": true, "let": true,
	"in": true, "of": true, "on": true, "for": true, "with": true, "and": true, "or": true, "is": true,
	"be": true, "do": true, "don": true, "t": true, "s": true, "i": true, "me": true, "can": true, "how": true,
	"내": true, "나": true, "안": true, "못": true, "수": true, "좀": true, "것": true, "ai가": true,
}

func split(text string) []string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	return slices.DeleteFunc(words, func(w string) bool { return fillers[w] })
}
