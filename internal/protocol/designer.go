package protocol

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// Designer code/name rules, shared by the sign-in popup (agent) and the server
// so both sides accept exactly the same input.
const (
	DesignerCodeMin = 2
	DesignerCodeMax = 10
	DesignerNameMax = 40
)

// NormalizeDesignerCode upper-cases and trims a designer code and checks it is
// 2-10 letters or digits ("ak" -> "AK").
func NormalizeDesignerCode(s string) (string, error) {
	code := strings.ToUpper(strings.TrimSpace(s))
	if len(code) < DesignerCodeMin || len(code) > DesignerCodeMax {
		return "", errors.New("the designer code must be 2-10 letters or digits")
	}
	for _, r := range code {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return "", errors.New("the designer code may contain only letters A-Z and digits")
		}
	}
	return code, nil
}

// NormalizeDesignerName trims and collapses whitespace in a designer's name and
// checks it is 2-40 characters.
func NormalizeDesignerName(s string) (string, error) {
	name := strings.Join(strings.Fields(s), " ")
	n := utf8.RuneCountInString(name)
	if n < 2 {
		return "", errors.New("please enter your name")
	}
	if n > DesignerNameMax {
		return "", errors.New("the name is too long (max 40 characters)")
	}
	return name, nil
}
