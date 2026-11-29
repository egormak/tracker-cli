package task

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// russianToQwerty maps a key of the Russian (ЙЦУКЕН) layout to the Latin letter on the same key.
var russianToQwerty = map[rune]rune{
	'й': 'q', 'ц': 'w', 'у': 'e', 'к': 'r', 'е': 't', 'н': 'y', 'г': 'u', 'ш': 'i', 'щ': 'o', 'з': 'p',
	'ф': 'a', 'ы': 's', 'в': 'd', 'а': 'f', 'п': 'g', 'р': 'h', 'о': 'j', 'л': 'k', 'д': 'l',
	'я': 'z', 'ч': 'x', 'с': 'c', 'м': 'v', 'и': 'b', 'т': 'n', 'ь': 'm',
}

var taskNameRe = regexp.MustCompile(`^[a-z0-9_-]+$`)

// fromRussianLayout returns the name as it would be typed on the same keys in the Latin
// layout ("утпдшыр" → "english"), and false when the name has no Russian letters or does not
// turn into a plausible task name.
func fromRussianLayout(name string) (string, bool) {
	var b strings.Builder
	converted := false
	for _, r := range name {
		if q, ok := russianToQwerty[unicode.ToLower(r)]; ok {
			b.WriteRune(q)
			converted = true
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	out := b.String()
	if !converted || !taskNameRe.MatchString(out) {
		return "", false
	}
	return out, true
}

// unknownTaskError is the message for a start the server refused because the name is not in
// the task list; it suggests the Latin name when the name was typed in the Russian layout.
func unknownTaskError(name string) error {
	if latin, ok := fromRussianLayout(name); ok {
		return fmt.Errorf("task %q is not in the task list; did you mean %q (typed in the Russian layout)?", name, latin)
	}
	return fmt.Errorf("task %q is not in the task list", name)
}
