package cli

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// usesCommands is the coop uses family's verbs; plain `coop uses` lists.
var usesCommands = []string{"set", "unset"}

const usesUsage = "coop uses [set <name> <folder|URL> | set <name>.<key> <value> | unset <name>]"

// usesKey is <name>.<key> for coop uses set: a provides: name, or a port name with a field.
var usesKey = regexp.MustCompile(`^([a-z][a-z0-9_]*)\.([a-z0-9_]+(\.(url|host|port|scheme))?)$`)

// cmdUses lists where each uses: dependency resolved on this computer, or records this computer's
// answer for one.
func (a *app) cmdUses(args []string) (int, error) {
	repo, p, err := loadProject(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	if len(args) == 0 {
		return listUses(context.Background(), os.Stdout, ui.For(os.Stdout), repo, p)
	}
	switch args[0] {
	case "set":
		if len(args) != 3 {
			if len(args) < 3 {
				return 2, ui.MissingArgument("<name> <folder|URL>", "coop uses set", usesUsage)
			}
			return 2, ui.UnexpectedArgument(args[3], "coop uses set", usesUsage)
		}
		return setUses(repo, p, args[1], args[2])
	case "unset":
		if len(args) != 2 {
			if len(args) < 2 {
				return 2, ui.MissingArgument("<name>", "coop uses unset", usesUsage)
			}
			return 2, ui.UnexpectedArgument(args[2], "coop uses unset", usesUsage)
		}
		if err := usesName(p, args[1]); err != nil {
			return 2, err
		}
		if err := box.SetUsesOverride(repo, args[1], "", ""); err != nil {
			return 1, err
		}
		ui.OK("uses.%s: back to %s", args[1], project.File)
		return 0, nil
	}
	return 2, extraArgErr(args[0], "coop uses", usesUsage, nil)
}

func usesName(p *project.Project, name string) error {
	if _, ok := p.Uses[name]; ok {
		return nil
	}
	names := slices.Sorted(maps.Keys(p.Uses))
	cause := "It lists none."
	if len(names) > 0 {
		cause = "It lists " + strings.Join(names, ", ") + "."
	}
	return ui.UnknownValue("dependency", name, "coop uses", project.File+" has no uses."+name+". "+cause, "")
}

func setUses(repo string, p *project.Project, target, value string) (int, error) {
	if match := usesKey.FindStringSubmatch(target); match != nil {
		if err := usesName(p, match[1]); err != nil {
			return 2, err
		}
		if value == "" || len(value) > 1024 || strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return 2, ui.InvalidOptionValue(value, target, "coop uses set", "A value is one line of 1 to 1024 bytes.", "coop uses set "+target+" <value>")
		}
		if err := box.SetUsesOverride(repo, match[1], match[2], value); err != nil {
			return 1, err
		}
		ui.OK("uses.%s: %s is %s on this computer", match[1], match[2], ui.SafeInline(value))
		return 0, nil
	}
	if err := usesName(p, target); err != nil {
		return 2, err
	}
	location, err := box.UsesTarget(value)
	if err != nil {
		return 2, ui.InvalidOptionValue(value, target, "coop uses set", err.Error()+".", "coop uses set "+target+" <folder|URL>")
	}
	if location == repo {
		return 2, ui.InvalidOptionValue(value, target, "coop uses set", "That is this project.", "coop uses set "+target+" <folder|URL>")
	}
	if err := box.SetUsesOverride(repo, target, "", location); err != nil {
		return 1, err
	}
	ui.OK("uses.%s: %s on this computer", target, location)
	ui.Note("Review the change: coop approve")
	return 0, nil
}

// listUses prints each dependency: where it resolved, whether its ports answer, and every value.
func listUses(ctx context.Context, w io.Writer, pal ui.Palette, repo string, p *project.Project) (int, error) {
	if len(p.Uses) == 0 {
		ui.Note("No dependencies: %s has no uses:.", project.File)
		return 0, nil
	}
	review, err := box.ReviewUses(ctx, repo, p)
	if err != nil {
		return 1, err
	}
	for i, use := range review.Uses {
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "%s  %s\n", pal.Bold(use.Name), use.Repo)
		rows := [][2]string{}
		switch {
		case use.Missing():
			rows = append(rows, [2]string{"Found:", "no (optional, so its variables are unset)"})
		default:
			rows = append(rows, [2]string{"Found:", ui.SafeInline(use.Location()) + " (" + use.From + ")"})
		}
		if !use.Missing() && use.URL == "" {
			state := "yes"
			if len(use.ReadyPorts()) == 0 {
				state = "not checked: it has no serve ports"
			} else if !use.Running() {
				state = "no"
			}
			rows = append(rows, [2]string{"Running:", state})
		}
		rows = append(rows, [2]string{"Start:", use.Start}, [2]string{"In loops:", use.InLoops})
		for _, variable := range slices.Sorted(maps.Keys(use.Env)) {
			rows = append(rows, [2]string{variable, ui.SafeInline(use.Env[variable])})
		}
		width := 0
		for _, row := range rows {
			width = max(width, len(row[0]))
		}
		for _, row := range rows {
			fmt.Fprintf(w, "  %s  %s\n", padRight(row[0], width), row[1])
		}
		for _, warning := range use.Warnings {
			fmt.Fprintf(w, "  %s\n", pal.Yellow(ui.SafeInline(warning)))
		}
	}
	if review.Pending() {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Not approved. Review: coop approve")
	}
	return 0, nil
}

const (
	usesApprovePrompt   = "Approve these dependencies for coop up and new runs?"
	usesApproveApproved = "Dependencies approved"
)

// approveUses is coop approve's review of uses:: each dependency with where it resolved, its start
// and loop policy and the host ports the box may reach. It asks only when that differs from what
// was approved. A dependency that does not resolve is reported after the network review, so it
// never holds that review up.
func approveUses(ctx context.Context, w io.Writer, repo string, confirm func(string) bool) (int, error) {
	p, err := project.Load(repo)
	if err != nil || len(p.Uses) == 0 {
		return 0, nil // the network review reports a project.yaml that does not load
	}
	review, err := box.ReviewUses(ctx, repo, p)
	if err != nil {
		return 1, err
	}
	if !review.Pending() {
		return 0, nil
	}
	writeUsesReview(w, ui.For(os.Stderr), review)
	if !confirm(usesApprovePrompt) {
		ui.Note("Dependencies not approved.")
		return 1, nil
	}
	if err := review.Approve(); err != nil {
		return 1, err
	}
	ui.OK("%s", usesApproveApproved)
	return 0, nil
}

func writeUsesReview(w io.Writer, pal ui.Palette, review box.UsesReview) {
	fmt.Fprintln(w, pal.Bold("Dependencies (uses: in "+project.File+")"))
	for _, use := range review.Uses {
		grant := use.Grant()
		location := grant.Location
		switch {
		case use.Missing():
			location = "not on this computer"
		case use.URL != "":
			location += " (outbound access to a remote dev server)"
		}
		fmt.Fprintf(w, "  %s  %s\n", pal.Bold(use.Name), use.Repo)
		fmt.Fprintf(w, "    at     %s\n", ui.SafeInline(location))
		fmt.Fprintf(w, "    start  %s, in loops %s\n", use.Start, use.InLoops)
		if len(use.Ports) > 0 {
			ports := make([]string, len(use.Ports))
			for i, port := range use.Ports {
				ports[i] = fmt.Sprintf("localhost:%d (port %d)", port.HostPort, port.Port)
			}
			fmt.Fprintf(w, "    ports  %s\n", strings.Join(ports, ", "))
		}
	}
	fmt.Fprintln(w)
}
