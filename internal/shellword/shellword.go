// Package shellword writes the commands co:op prints, so an argument reads the same in every one
// and a person's shell reads back exactly that argument.
package shellword

import "strings"

// Quote is arg as one word of sh, bash and zsh: as it is when no shell gives a character of it a
// meaning, else in single quotes. A leading "=" is quoted because zsh replaces =name with a
// command's path. Quotes do not keep a command from reading a leading "-" as an option, and a
// control character stays in the word: a caller that prints untrusted text decides about both.
func Quote(arg string) string {
	if arg != "" && arg[0] != '=' && strings.IndexFunc(arg, special) < 0 {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// Join is args as one command line.
func Join(args []string) string {
	words := make([]string, len(args))
	for i, arg := range args {
		words[i] = Quote(arg)
	}
	return strings.Join(words, " ")
}

func special(r rune) bool {
	return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:=@%+,", r))
}
