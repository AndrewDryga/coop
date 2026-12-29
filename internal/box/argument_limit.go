package box

import (
	"fmt"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/ui"
)

// argumentLimit is the size Linux refuses for one program argument, 32 pages
// of 4096 bytes with the byte that ends it. The box's own exec then fails with
// only "argument list too long", after everything for the box was set up.
const argumentLimit = 32 * 4096

// CheckArguments refuses a command with an argument no box can start it with.
// Run checks every command. A caller that prepares something first, such as a
// private checkout, checks what the person typed before that. rows name a way
// that works.
func CheckArguments(command []string, rows ...[2]string) error {
	for i, arg := range command {
		if len(arg) < argumentLimit {
			continue
		}
		start := arg[:40]
		for !utf8.ValidString(start) && len(start) > 40-utf8.UTFMax {
			start = start[:len(start)-1]
		}
		headline := fmt.Sprintf("Argument %d of %s is too long", i, ui.SafeInline(command[0]))
		if i == 0 {
			headline = "The command name is too long"
		}
		return &ui.UsageError{Headline: headline,
			Cause: fmt.Sprintf("It starts with %q and has %d bytes. Linux takes at most %d bytes in one argument.\nPut the text in a file in the project and pass the file's name.",
				start, len(arg), argumentLimit-1), Rows: rows}
	}
	return nil
}
