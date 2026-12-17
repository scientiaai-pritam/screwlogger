package protocol

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Designer code/name rules, shared by the sign-in popup (agent) and the server
// so both sides accept exactly the same input.
const (
	DesignerCodeMin = 2
	DesignerCodeMax = 10
	DesignerNameMax = 40
)

// NormalizeDesignerCode trims and upper-cases a designer code ("ak" -> "AK")
// and checks it is 2-10 characters: letters, digits, and special characters
// are all allowed, spaces and control characters are not (a stray space would
// split one designer into two codes).
func NormalizeDesignerCode(s string) (string, error) {
	code := strings.ToUpper(strings.TrimSpace(s))
	n := utf8.RuneCountInString(code)
	if n < DesignerCodeMin || n > DesignerCodeMax {
		return "", errors.New("the designer code must be 2-10 characters")
	}
	for _, r := range code {
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return "", errors.New("the designer code cannot contain spaces")
		}
	}
	return code, nil
}

// NormalizeDesignerName trims and collapses spaces in a designer's name and
// checks it is 2-40 characters of letters and spaces only.
func NormalizeDesignerName(s string) (string, error) {
	name := strings.Join(strings.Fields(s), " ")
	for _, r := range name {
		if !IsDesignerNameRune(r) {
			return "", errors.New("the name may contain only letters and spaces")
		}
	}
	n := utf8.RuneCountInString(name)
	if n < 2 {
		return "", errors.New("please enter your name")
	}
	if n > DesignerNameMax {
		return "", errors.New("the name is too long (max 40 characters)")
	}
	return name, nil
}

// IsDesignerNameRune reports whether r may appear in a designer's name: a
// letter (any script) or a space.
func IsDesignerNameRune(r rune) bool { return unicode.IsLetter(r) || r == ' ' }
