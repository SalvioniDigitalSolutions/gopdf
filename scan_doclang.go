package gopdf

import (
	"strings"
	"unicode"
)

// latinStopwords are frequent function words that tell apart the common
// Latin-script languages. Words two languages share ("de", "a", "in") are
// left out, so that each hit is evidence for one language only.
var latinStopwords = map[string][]string{
	"en": {"the", "and", "of", "to", "is", "that", "with", "for", "this", "are", "be", "by", "have", "from", "which", "will", "was", "were", "has", "it"},
	"de": {"der", "die", "und", "das", "ist", "nicht", "mit", "den", "dem", "sich", "auf", "für", "eine", "ein", "auch", "wird", "werden", "sind", "zu", "im"},
	"fr": {"le", "la", "les", "et", "des", "est", "une", "pour", "dans", "du", "que", "qui", "sur", "pas", "au", "aux", "sont", "avec", "ce", "nous"},
	"es": {"el", "los", "las", "y", "del", "es", "una", "por", "para", "con", "que", "se", "su", "al", "como", "más", "pero", "sus", "está", "son"},
	"it": {"il", "lo", "gli", "e", "della", "di", "che", "è", "una", "per", "non", "con", "sono", "del", "nel", "alla", "anche", "come", "più", "questo"},
	"pt": {"o", "os", "as", "e", "do", "da", "dos", "das", "que", "não", "uma", "para", "com", "por", "em", "no", "na", "mais", "seu", "são"},
	"nl": {"het", "een", "en", "van", "is", "niet", "met", "op", "voor", "dat", "zijn", "te", "ook", "aan", "worden", "wordt", "bij", "deze", "naar", "door"},
}

// latinStopwordIndex maps each stopword to the languages it counts for.
var latinStopwordIndex = func() map[string][]string {
	idx := map[string][]string{}
	for lang, words := range latinStopwords {
		for _, w := range words {
			idx[w] = append(idx[w], lang)
		}
	}
	return idx
}()

// detectTextLanguage returns the BCP-47 primary language of text: the
// dominant script decides it for non-Latin scripts; Latin text is told
// apart by its function words. It returns "" when the text does not say.
func detectTextLanguage(text string) string {
	if lg := inferBlockBCP47Lang(text, ""); lg != "" {
		return lg
	}
	hits := map[string]int{}
	words := 0
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r)
	}) {
		words++
		langs := latinStopwordIndex[w]
		if len(langs) == 1 {
			hits[langs[0]]++
		}
	}
	best, second, bestLang := 0, 0, ""
	for _, lang := range []string{"en", "de", "fr", "es", "it", "pt", "nl"} {
		switch n := hits[lang]; {
		case n > best:
			second, best, bestLang = best, n, lang
		case n > second:
			second = n
		}
	}
	// A handful of hits, well ahead of the next language.
	if best < 5 || best*2 < second*3 || words == 0 {
		return ""
	}
	return bestLang
}

// detectDocumentLanguage returns the language of the text read on the
// converted pages, or "" when it cannot tell.
func detectDocumentLanguage(results []convertedPageData) string {
	var b strings.Builder
	for _, res := range results {
		if len(res.report.Words) > 0 {
			for _, w := range res.report.Words {
				b.WriteString(w.Text)
				b.WriteByte(' ')
			}
		} else {
			for _, bl := range res.report.Blocks {
				b.WriteString(bl.Text)
				b.WriteByte(' ')
			}
		}
		if b.Len() > 1<<20 {
			break
		}
	}
	return detectTextLanguage(b.String())
}
