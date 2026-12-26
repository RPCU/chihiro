package main

import (
	"errors"
	"fmt"
	"strings"
)

// parseLine splits a line into the commands of a pipeline. It knows quotes,
// backslashes and "|", and nothing else a shell does: no variables, no
// substitution, no redirection, no command lists. Those are refused with an
// explanation instead of being passed on as text, so nobody mistakes what ran.
func parseLine(line string) ([][]string, error) {
	var (
		stages [][]string
		args   []string
		word   strings.Builder
		inWord bool
	)
	endWord := func() {
		if inWord {
			args = append(args, word.String())
			word.Reset()
			inWord = false
		}
	}

	runes := []rune(line)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch r {
		case ' ', '\t':
			endWord()
		case '\'':
			end := i + 1
			for end < len(runes) && runes[end] != '\'' {
				end++
			}
			if end == len(runes) {
				return nil, errors.New("missing closing '")
			}
			word.WriteString(string(runes[i+1 : end]))
			inWord = true
			i = end
		case '"':
			i++
			for i < len(runes) && runes[i] != '"' {
				if runes[i] == '\\' && i+1 < len(runes) && (runes[i+1] == '"' || runes[i+1] == '\\') {
					i++
				}
				word.WriteRune(runes[i])
				i++
			}
			if i >= len(runes) {
				return nil, errors.New("missing closing \"")
			}
			inWord = true
		case '\\':
			if i+1 == len(runes) {
				return nil, errors.New("nothing after the last \\")
			}
			i++
			word.WriteRune(runes[i])
			inWord = true
		case '|':
			if i+1 < len(runes) && runes[i+1] == '|' {
				return nil, errors.New("|| is not available here, only | is")
			}
			endWord()
			if len(args) == 0 {
				return nil, errors.New("nothing before |")
			}
			stages = append(stages, args)
			args = nil
		case ';', '&', '<', '>', '`':
			return nil, fmt.Errorf("%c is not available here: only commands joined with | (put it in quotes to use it as text)", r)
		case '$':
			if i+1 < len(runes) && (runes[i+1] == '(' || runes[i+1] == '{') {
				return nil, errors.New("$( and ${ are not available here (put them in single quotes to use them as text)")
			}
			word.WriteRune(r)
			inWord = true
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	endWord()
	if len(args) == 0 {
		if len(stages) > 0 {
			return nil, errors.New("nothing after |")
		}
		return nil, nil
	}
	return append(stages, args), nil
}
