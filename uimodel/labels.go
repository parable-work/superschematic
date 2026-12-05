package uimodel

import (
	"strings"
	"unicode"

	ir "github.com/parable-work/superschematic/ir"
)

// The label rule a form and a display component share: a field is labeled
// by its @docs title, else its name in words; an enum's member by its
// title, else its name in words (D44, amended).

// FieldLabel is a field's label: its @docs title, or its name in words.
func FieldLabel(field *ir.FieldDef) string {
	if field.Title != "" {
		return field.Title
	}
	return Humanize(field.Name)
}

// Noun names one instance of an object type: its @display noun, else its
// name in words.
func Noun(typeDef *ir.TypeDef) string {
	if typeDef.Display != nil && typeDef.Display.Noun != "" {
		return typeDef.Display.Noun
	}
	return Humanize(typeDef.Name)
}

// FirstLine is a description's first line, a field's hint under its label
// or a record's doc.
func FirstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return strings.TrimSpace(line)
}

// Option is one member of an enum: the value its JSON holds and its label,
// an option of a form's select or a group's checkbox, and the label a
// display component shows for the value.
type Option struct {
	Value string
	Label string
}

// EnumOptions is each member of enum: the value its JSON holds and its
// label, the member's title, else its name in words. A form's select and
// checkbox group, a filter's, and the label a display component shows
// for a value all take their labels from it.
func EnumOptions(enum *ir.EnumDef) []Option {
	options := make([]Option, 0, len(enum.Values))
	for _, value := range enum.Values {
		options = append(options, Option{Value: SerializedValue(value), Label: memberLabel(value)})
	}
	return options
}

// SerializedValue is the value an enum's member's JSON holds: its
// serialized form, else its name.
func SerializedValue(value ir.EnumValueDef) string {
	if value.SerializedAs != "" {
		return value.SerializedAs
	}
	return value.Name
}

func memberLabel(value ir.EnumValueDef) string {
	if value.Title != "" {
		return value.Title
	}
	return Humanize(value.Name)
}

// SharedLabel is two members of an enum that take one label, ignoring
// case: a select would offer the label twice, and a table could not tell
// the members apart.
type SharedLabel struct {
	// First and Second are the members' names, in the enum's order.
	First  string
	Second string
	// Label is the first member's label.
	Label string
}

// SharedLabels is each later member of enum whose label, ignoring case, an
// earlier member's is, paired with the first such member. The IR refuses
// two members one title, but not a title that is another member's name in
// words, nor two names in the same words ({OnHold, Paused /** @title On
// hold */}); a @title on either member tells them apart.
func SharedLabels(enum *ir.EnumDef) []SharedLabel {
	options := EnumOptions(enum)
	var out []SharedLabel
	for i, option := range options {
		for j := range i {
			if strings.EqualFold(options[j].Label, option.Label) {
				out = append(out, SharedLabel{First: enum.Values[j].Name, Second: enum.Values[i].Name, Label: options[j].Label})
				break
			}
		}
	}
	return out
}

// Humanize is a camelCase or PascalCase name in words, the first
// capitalized: displayName is "Display name". A number that ends a word
// is a word of its own, line1 "Line 1" and addressLine2 "Address line 2",
// unless it follows an acronym or a single letter, which keep it (awsS3Bucket
// is "Aws S3 bucket", userID2 "User ID2", v2 "V2"), or letters follow it
// (md5sum is "Md5sum").
func Humanize(name string) string {
	var words []string
	var word []rune
	runes := []rune(name)
	for i, r := range runes {
		boundary := unicode.IsUpper(r) && i > 0 && (unicode.IsLower(runes[i-1]) || i+1 < len(runes) && unicode.IsLower(runes[i+1]))
		boundary = boundary || numberEndsWord(runes, i, word)
		if r == '_' || r == '-' || r == ' ' || boundary {
			if len(word) > 0 {
				words = append(words, string(word))
			}
			word = nil
			if r == '_' || r == '-' || r == ' ' {
				continue
			}
		}
		word = append(word, r)
	}
	if len(word) > 0 {
		words = append(words, string(word))
	}
	for i, w := range words {
		if i > 0 && !isAcronym(w) {
			words[i] = strings.ToLower(w)
		}
	}
	text := strings.Join(words, " ")
	if text == "" {
		return name
	}
	first := []rune(text)
	first[0] = unicode.ToUpper(first[0])
	return string(first)
}

// LowerFirst is a label as a word inside a sentence: its first letter lower
// case, unless the word is an acronym.
func LowerFirst(label string) string {
	word, _, _ := strings.Cut(label, " ")
	if isAcronym(word) {
		return label
	}
	runes := []rune(label)
	if len(runes) == 0 {
		return label
	}
	runes[0] = unicode.ToLower(runes[0])
	return string(runes)
}

func isAcronym(word string) bool {
	return len(word) > 1 && strings.ToUpper(word) == word
}

// numberEndsWord reports whether the digit at runes[i] starts a number that
// is a word of its own after word, the letters before it: word is two
// letters or more and no acronym, and the number ends the name or is
// followed by a separator or a capital, not by a lowercase letter.
func numberEndsWord(runes []rune, i int, word []rune) bool {
	if !unicode.IsDigit(runes[i]) || len(word) < 2 || !unicode.IsLetter(word[len(word)-1]) || isAcronym(string(word)) {
		return false
	}
	for _, r := range word {
		if !unicode.IsLetter(r) {
			return false
		}
	}
	j := i
	for j < len(runes) && unicode.IsDigit(runes[j]) {
		j++
	}
	return j == len(runes) || !unicode.IsLower(runes[j])
}
