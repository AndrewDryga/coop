package scaffold

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Adding a service to a project that already has one. This is an EDIT, not a rewrite: the file
// may carry a person's own services, their comments, their ports and their volumes, and none of
// that survives a YAML re-marshal. So the block is spliced in as text, exactly the way
// project.yaml's subproject registration works, and the result is parsed before it is written —
// a file coop cannot re-read is a file coop must not leave behind.
//
// Nothing here starts anything. Adding a service and running it are two decisions, and the second
// one belongs to the person typing `coop up`.

// ComposeAddition reports what an additive service edit did, so the caller can say it exactly.
type ComposeAddition struct {
	Created  bool     // the file did not exist and was written whole
	Added    []string // catalog names added, in catalog order
	Existing []string // catalog names already configured, in catalog order
}

// ComposeCollision is a service or volume name the catalog wants that the project already uses
// for something else. Coop will not rename or replace it: the name is the project's, and a second
// database sharing an existing volume would mix two services' data.
type ComposeCollision struct {
	Catalog string // the catalog service that could not be added
	Name    string // the Compose service or volume name already taken
	Volume  bool   // Name is a volume, not a service
}

func (e *ComposeCollision) Error() string {
	if e.Volume {
		return fmt.Sprintf("the volume name %s is already declared in this file", e.Name)
	}
	return fmt.Sprintf("the name %s is already used by a different service", e.Name)
}

// ComposePlacementError is a Compose file that reads fine but whose layout coop's text edit cannot
// follow — services indented by other than two spaces, a comment on the services: line. Nothing
// was written, and the file itself needs no fix.
type ComposePlacementError struct{}

func (*ComposePlacementError) Error() string {
	return "co:op could not place the new service in this file's layout"
}

// ComposeParseError is a Compose file coop could not read. The line is the parser's, so the fix
// is an edit at a place the person can find.
type ComposeParseError struct {
	Line    int
	Problem string
}

func (e *ComposeParseError) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("YAML line %d: %s", e.Line, e.Problem)
	}
	return e.Problem
}

// ServiceName is the Compose service a catalog entry writes — "postgres" writes a service called
// "db" — so a caller can report the mapping a person will see in their file.
func ServiceName(catalog string) string { return composeCatalog[catalog].service }

// AddComposeServices adds the named catalog services to rel (repo-relative) without disturbing
// anything already in it. An absent file is created from the catalog; an existing one is edited in
// place. A failed write preserves the original.
func AddComposeServices(repo, rel string, services []string) (ComposeAddition, error) {
	return addComposeServices(repo, rel, services, writeAndSync)
}

func addComposeServices(repo, rel string, services []string, write scaffoldFileWrite) (ComposeAddition, error) {
	var out ComposeAddition
	dest := filepath.Join(repo, filepath.FromSlash(rel))
	if !filepath.IsLocal(rel) {
		return out, fmt.Errorf("compose path %s must be inside the repository", rel)
	}
	checkedRel, err := repoRelativePath(repo, dest)
	if err != nil {
		return out, err
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return out, fmt.Errorf("open scaffold root %s: %w", repo, err)
	}
	defer root.Close()
	before, present, err := readProjectFile(root, checkedRel, rel)
	if err != nil {
		return out, err
	}
	if !present {
		content := composeFor(services)
		if content == "" {
			return out, nil
		}
		created, err := writeNewRepoFile(repo, dest, []byte(content), 0o644, write)
		if err != nil {
			return out, err
		}
		if !created { // a file appeared after the read; an exclusive create never overwrites it
			return out, fmt.Errorf("%s already exists", rel)
		}
		out.Created = true
		for _, name := range ComposeServices {
			if slices.Contains(services, name) {
				out.Added = append(out.Added, name)
			}
		}
		return out, nil
	}
	defer before.dir.Close()
	data := before.data
	existing, err := composeServiceImages(data)
	if err != nil {
		return out, err
	}
	var declared struct {
		Volumes map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(data, &declared); err != nil {
		line, problem := yamlProblem(err)
		return out, &ComposeParseError{Line: line, Problem: problem}
	}
	text := string(data)
	for _, name := range ComposeServices {
		if !slices.Contains(services, name) {
			continue
		}
		unit := composeCatalog[name]
		image, taken := existing[unit.service]
		switch {
		case taken && strings.HasPrefix(image, unit.image):
			// The same service under the same name: already configured, and its data stays put.
			out.Existing = append(out.Existing, name)
			continue
		case taken:
			return ComposeAddition{}, &ComposeCollision{Catalog: name, Name: unit.service}
		}
		if _, used := declared.Volumes[unit.volume]; unit.volume != "" && used {
			return ComposeAddition{}, &ComposeCollision{Catalog: name, Name: unit.volume, Volume: true}
		}
		text = spliceService(text, unit)
		out.Added = append(out.Added, name)
	}
	if len(out.Added) == 0 {
		return out, nil
	}
	// Re-read what the edit produced before it reaches disk: a Compose file Docker Compose refuses
	// would break `coop up` for a project that was working a moment ago. The generic decode reads
	// every mapping, so a duplicate key anywhere fails; the edit must also keep every service and
	// add the new ones. The original read fine, so a failure here is coop's placement, not the file.
	var whole map[string]any
	after, err := composeServiceImages([]byte(text))
	if err != nil || yaml.Unmarshal([]byte(text), &whole) != nil {
		return ComposeAddition{}, &ComposePlacementError{}
	}
	for service, image := range existing {
		if got, kept := after[service]; !kept || got != image {
			return ComposeAddition{}, &ComposePlacementError{}
		}
	}
	for _, name := range out.Added {
		if unit := composeCatalog[name]; after[unit.service] == "" {
			return ComposeAddition{}, &ComposePlacementError{}
		}
	}
	if err := replaceProjectFile(before, rel, []byte(text), write); err != nil {
		return ComposeAddition{}, err
	}
	return out, nil
}

// spliceService inserts one service block at the end of the services mapping and declares its
// volume, leaving every existing line — comments included — byte for byte where it was.
func spliceService(text string, unit composeUnit) string {
	lines := strings.Split(text, "\n")
	insert := func(at int, block []string) {
		lines = append(lines[:at], append(block, lines[at:]...)...)
	}
	if at, ok := blockEnd(lines, "services:"); ok {
		insert(at, strings.Split(strings.TrimRight(unit.block, "\n"), "\n"))
	} else {
		lines = append(lines, "services:")
		lines = append(lines, strings.Split(strings.TrimRight(unit.block, "\n"), "\n")...)
	}
	if unit.volume != "" {
		if at, ok := blockEnd(lines, "volumes:"); ok {
			insert(at, []string{"  " + unit.volume + ":"})
		} else {
			lines = append(lines, "volumes:", "  "+unit.volume+":")
		}
	}
	joined := strings.Join(lines, "\n")
	if !strings.HasSuffix(joined, "\n") {
		joined += "\n"
	}
	return joined
}

// blockEnd finds the index just past the last line of a top-level mapping, skipping the blank and
// comment lines that trail it — so an inserted entry lands inside the block rather than after a
// comment that introduces the next one.
func blockEnd(lines []string, key string) (int, bool) {
	start := -1
	for i, line := range lines {
		if strings.TrimRight(line, " \t") == key {
			start = i
			break
		}
	}
	if start < 0 {
		return 0, false
	}
	end := start + 1
	for i := start + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue // may belong to this block or the next; the last indented line decides
		}
		if !strings.HasPrefix(lines[i], " ") && !strings.HasPrefix(lines[i], "\t") {
			break // a new top-level key ends the block
		}
		end = i + 1
	}
	return end, true
}

// composeServiceImages maps each declared service to the image it runs, and is also the file's
// parse check: a Compose file coop cannot read is reported with the line the parser stopped on
// rather than silently treated as having no services.
func composeServiceImages(data []byte) (map[string]string, error) {
	var doc struct {
		Services map[string]struct {
			Image string `yaml:"image"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		line, problem := yamlProblem(err)
		return nil, &ComposeParseError{Line: line, Problem: problem}
	}
	images := map[string]string{}
	for name, service := range doc.Services {
		images[name] = service.Image
	}
	return images, nil
}

// yamlProblem pulls the line number and message out of a yaml error, whose text is
// "yaml: line N: <problem>" or a type-error list.
func yamlProblem(err error) (int, string) {
	msg := err.Error()
	if typed, ok := err.(*yaml.TypeError); ok && len(typed.Errors) > 0 {
		msg = typed.Errors[0]
	}
	msg = strings.TrimPrefix(msg, "yaml: ")
	line := 0
	if rest, ok := strings.CutPrefix(msg, "line "); ok {
		if number, tail, found := strings.Cut(rest, ":"); found {
			if _, scanErr := fmt.Sscanf(number, "%d", &line); scanErr == nil {
				msg = strings.TrimSpace(tail)
			}
		}
	}
	return line, msg
}
