package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

var (
	whitespaceOnly    = regexp.MustCompile("(?m)^[ \t]+$")
	leadingWhitespace = regexp.MustCompile("(?m)(^[ \t]*)(?:[^ \t\n])")
)

func dedent(format string, args ...any) string {
	if format[0] == '\n' {
		format = format[1:]
	}
	format = whitespaceOnly.ReplaceAllString(format, "")
	var margin string
loop:
	for i, indent := range leadingWhitespace.FindAllStringSubmatch(format, -1) {
		switch {
		case i == 0:
			margin = indent[1]
		case strings.HasPrefix(indent[1], margin):
			continue
		case strings.HasPrefix(margin, indent[1]):
			margin = indent[1]
		default:
			margin = ""
			break loop
		}
	}
	if margin != "" {
		format = regexp.MustCompile("(?m)^"+margin).ReplaceAllString(format, "")
	}
	return fmt.Sprintf(format, args...)
}

func nanoid() string {
	randomBytes := make([]byte, 8)
	rand.Read(randomBytes)
	return hex.EncodeToString(randomBytes)
}
