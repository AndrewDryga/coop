package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/ui"
)

// coop up --json and coop up --digest <digest> --yes: the questions coop up asks at a terminal, as
// values a program can show, and a start that answers them. The digest covers everything a yes saves
// or a start attaches: the Compose file's bytes, the Docker daemon, each volume's identity, the service
// image IDs and the secret files. A start with the digest takes its answers from its options and starts
// only while the review still has that digest. A start with neither a terminal nor a digest is refused
// as before: a start without a terminal must name the exact current review.
//
// coop up --serve --json reviews a dev-server start: the same questions, the uses: dependencies the
// start restarts, and the serve object, which only a serve review has, so a serve digest and a plain
// one never answer each other.

// upDocumentVersion is the version of coop up --json's document.
const upDocumentVersion = 1

type upReviewJSON struct {
	Version int    `json:"version"`
	Project string `json:"project"`
	// Compose is the Compose file's path in the project, and ComposeSHA256 the digest of its bytes.
	Compose       string `json:"compose"`
	ComposeSHA256 string `json:"compose_sha256"`
	// UsesSHA256 binds a start to the approved producers and ports.
	UsesSHA256 string `json:"uses_sha256,omitempty"`
	// The Docker daemon the volumes are on, when the services use volumes outside the project.
	Daemon *upDaemonJSON `json:"daemon,omitempty"`
	// Volumes are the Docker volumes outside the project's own storage the services attach, and
	// AskVolumes whether the yes approves them: it is false for volumes approved before.
	Volumes    []upVolumeJSON `json:"volumes,omitempty"`
	VolumeKind string         `json:"volume_kind,omitempty"`
	AskVolumes bool           `json:"ask_volumes"`
	// Images are the exact local service images an approval pins.
	Images []upImageJSON `json:"images,omitempty"`
	// SecretFiles are the hidden secret files the services ask to read; a start reveals them only
	// with --allow-secret-files. Hidden are the ones that stay hidden whatever the answer.
	SecretFiles []upSecretFileJSON `json:"secret_files,omitempty"`
	Hidden      []upHiddenFileJSON `json:"hidden,omitempty"`
	// Renewal: a service image changed since the secret files were approved, so declining them
	// stops the start instead of hiding them.
	Renewal bool `json:"renewal,omitempty"`
	// RestartUses are the uses: dependencies coop up started before coop approve changed the ports
	// this project uses from them. The yes restarts them; a terminal asks about each.
	RestartUses []string `json:"restart_uses,omitempty"`
	// StartUses are the uses: dependencies the start starts first, each in its own checkout, because
	// they are start: auto and not running. They were approved with coop approve, and uses_sha256
	// binds each one's name, checkout and ports. The digest leaves the list out: whether one runs is
	// decided when the start starts it, as before, so a dependency started meanwhile is not refused.
	StartUses []upStartUseJSON `json:"start_uses,omitempty"`
	// Serve is the dev server a coop up --serve start runs; nil in a plain review.
	Serve *upServeJSON `json:"serve,omitempty"`
	// NeedsTerminal is why only coop up at a terminal can answer this review.
	NeedsTerminal string `json:"needs_terminal,omitempty"`
	Digest        string `json:"digest"`
}

// upServeJSON is the dev server a reviewed coop up --serve starts: serve.command, under --watch or
// not, with this networking. Services says whether coop up starts the Compose services itself, which
// it does only with open networking; otherwise the box starts the ones its approval names.
type upServeJSON struct {
	Command  string `json:"command"`
	Watch    bool   `json:"watch"`
	Egress   string `json:"egress"`
	Services bool   `json:"services"`
}

// upStartUseJSON is one dependency a start starts: its uses: name, its checkout, and the host ports
// this project uses from it, all as coop approve recorded them.
type upStartUseJSON struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Ports []int  `json:"ports,omitempty"`
}

type upDaemonJSON struct {
	ID       string `json:"id"`
	Endpoint string `json:"endpoint"`
}

type upVolumeJSON struct {
	Name     string `json:"name"`
	Writable bool   `json:"writable"`
	// UsedBy is each service that attaches it, with the path inside, as "db → /data".
	UsedBy []string `json:"used_by"`
	// New: the volume does not exist yet; the yes creates it as a plain local volume.
	New        bool   `json:"new,omitempty"`
	Mountpoint string `json:"mountpoint,omitempty"`
	Created    string `json:"created,omitempty"`
}

type upImageJSON struct {
	Service  string `json:"service"`
	Image    string `json:"image"`
	ID       string `json:"id"`
	Previous string `json:"previous,omitempty"`
}

type upSecretFileJSON struct {
	Path      string `json:"path"`
	Requested bool   `json:"requested"`
	New       bool   `json:"new,omitempty"`
	// Folder says who gets a folder co:op cannot read. Path is a file without it.
	Folder []upFolderUseJSON `json:"folder,omitempty"`
	// Changed says that the last approval was for another folder with this name.
	Changed bool `json:"changed,omitempty"`
}

type upFolderUseJSON struct {
	Service  string `json:"service"`
	Writable bool   `json:"writable"`
}

type upHiddenFileJSON struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// upAnswers are a reviewed start's answers: the digest of the review shown, which the yes answers,
// whether the services may read the secret files, and whether the dependencies in restart_uses restart.
// scope is what the review bound besides the Compose file, carried to the services start so its second
// review is the same document.
type upAnswers struct {
	digest      string
	secretFiles bool
	restartUses bool
	scope       upReviewScope
}

// upReviewScope is what a review covers besides the Compose file: the approved dependencies, the ones
// the start restarts or starts, and for coop up --serve its dev server, with serve.command unescaped.
type upReviewScope struct {
	usesSHA256  string
	restartUses []string
	startUses   []upStartUseJSON
	serve       *upServeJSON
}

// fill sets the scope's fields in doc, passing serve.command and each started dependency's name and
// checkout through text. A command JSON cannot carry exactly needs a terminal.
func (s upReviewScope) fill(doc *upReviewJSON, text func(string) string) {
	doc.UsesSHA256, doc.RestartUses = s.usesSHA256, s.restartUses
	for _, use := range s.startUses {
		doc.StartUses = append(doc.StartUses, upStartUseJSON{Name: text(use.Name), Path: text(use.Path), Ports: use.Ports})
	}
	if s.serve != nil {
		serve := *s.serve
		serve.Command = text(serve.Command)
		doc.Serve = &serve
		// JSON would carry two different invalid commands as the same U+FFFD text, and so one digest.
		if !utf8.ValidString(s.serve.Command) {
			doc.NeedsTerminal = strings.TrimSpace(doc.NeedsTerminal + " serve.command is not valid UTF-8, so JSON cannot carry it exactly.")
		}
	}
}

// command is the coop up command this review belongs to, with rest after its options.
func (s upReviewScope) command(rest string) string {
	c := "coop up"
	if s.serve != nil {
		c += " --serve"
		if s.serve.Watch {
			c += " --watch"
		}
	}
	return c + " " + rest
}

// upScopeDocument is the review of a start that runs no Compose file of its own: a consumer whose
// dependencies are all it starts, or a dev server whose services are not coop up's to start.
func upScopeDocument(repo string, scope upReviewScope) upReviewJSON {
	doc := upReviewJSON{Version: upDocumentVersion, Project: repo}
	raw := doc
	scope.fill(&doc, ui.SafeInline)
	scope.fill(&raw, func(text string) string { return text })
	doc.Digest = upReviewDigest(raw)
	return doc
}

// upReviewDocument is a start's review as values. Every string but the project's paths is made safe
// to show, as the terminal shows it. The digest covers the same values unescaped, so two reviews never
// share it because their text escapes alike, and also the Compose file's exact bytes.
func upReviewDocument(repo, rel string, review *box.ServiceStartReview, scope upReviewScope) upReviewJSON {
	doc := upReviewValues(repo, rel, review, ui.SafeInline)
	raw := upReviewValues(repo, rel, review, func(text string) string { return text })
	scope.fill(&doc, ui.SafeInline)
	scope.fill(&raw, func(text string) string { return text })
	doc.Digest = upReviewDigest(raw)
	return doc
}

// upReviewValues is the review's document with each string from Docker or the Compose file passed
// through text.
func upReviewValues(repo, rel string, review *box.ServiceStartReview, text func(string) string) upReviewJSON {
	doc := upReviewJSON{Version: upDocumentVersion, Project: repo, Compose: rel, ComposeSHA256: review.ComposeDigest(),
		AskVolumes: review.VolumeApprovalNeeded, Renewal: review.Renewal()}
	raw := []string{repo, rel}
	if len(review.Volumes) > 0 {
		doc.Daemon = &upDaemonJSON{ID: text(review.DaemonID()), Endpoint: text(review.Endpoint())}
		doc.VolumeKind = serviceVolumeKind(review)
	}
	for _, volume := range review.Volumes {
		row := upVolumeJSON{Name: text(volume.Name), Writable: volume.Writable, UsedBy: []string{},
			New: slices.Contains(review.NewVolumes, volume.Name)}
		for _, consumer := range volume.Consumers {
			row.UsedBy = append(row.UsedBy, text(consumer))
		}
		if identity, ok := review.VolumeIdentity(volume.Name); ok {
			row.Mountpoint, row.Created = text(identity.Mountpoint), text(identity.CreatedAt)
			raw = append(raw, identity.Mountpoint)
		}
		doc.Volumes = append(doc.Volumes, row)
	}
	images, refs, previous := review.Images(), review.ImageRefs(), review.PreviousImages()
	services := make([]string, 0, len(images))
	for name := range images {
		services = append(services, name)
	}
	sort.Strings(services)
	for _, name := range services {
		image := upImageJSON{Service: text(name), Image: text(refs[name]), ID: text(images[name])}
		if old := previous[name]; old != "" && old != images[name] {
			image.Previous = text(old)
		}
		doc.Images = append(doc.Images, image)
	}
	if secrets := review.Secrets; secrets != nil {
		for _, f := range secrets.Files {
			row := upSecretFileJSON{Path: text(f.Path), Requested: f.Requested, New: f.New, Changed: f.Changed}
			for _, use := range f.Folder {
				row.Folder = append(row.Folder, upFolderUseJSON{Service: text(use.Service), Writable: use.Writable})
			}
			doc.SecretFiles = append(doc.SecretFiles, row)
			raw = append(raw, f.Path)
		}
		for _, f := range secrets.Blocked {
			doc.Hidden = append(doc.Hidden, upHiddenFileJSON{Path: text(f.Path), Reason: text(f.BlockReason)})
			raw = append(raw, f.Path)
		}
	}
	doc.NeedsTerminal = notUTF8(raw)
	return doc
}

// Bind the start to the exact approved grants without printing checkout paths
// or remote locations. ReviewUses has already checked the current grants.
func upUsesDigest(grants []box.UseGrant) string {
	if len(grants) == 0 {
		return ""
	}
	data, err := json.Marshal(grants)
	if err != nil {
		panic(fmt.Sprintf("coop up dependencies: %v", err)) // plain values always marshal
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// upReviewDigest covers the whole document but its digest and start_uses, which uses_sha256 covers.
func upReviewDigest(doc upReviewJSON) string {
	doc.Digest, doc.StartUses = "", nil
	data, err := json.Marshal(doc)
	if err != nil {
		panic(fmt.Sprintf("coop up review digest: %v", err)) // plain values always marshal
	}
	sum := sha256.Sum256(append([]byte("coop-up-review-v1\x00"), data...))
	return hex.EncodeToString(sum[:])
}

// printUpReview is coop up --json's output.
func printUpReview(doc upReviewJSON) error {
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return err
}

// upAnswerable refuses a reviewed start whose review is not the one shown, or whose answers do not
// fit it. Nothing is saved or started before it passes.
func upAnswerable(doc upReviewJSON, answers *upAnswers) error {
	start := func(without, keep string, kept bool) string {
		rest := "--digest " + answers.digest + " --yes"
		if kept {
			rest += " " + keep
		}
		return "Start without " + without + ": " + answers.scope.command(rest)
	}
	switch {
	case doc.NeedsTerminal != "":
		return reported("Services were not started", doc.NeedsTerminal, "Run "+strings.TrimSpace(answers.scope.command(""))+" at a terminal.")
	case doc.Digest != answers.digest:
		return reported("Services were not started", "The services review changed since it was shown.",
			"Review it again: "+answers.scope.command("--json"))
	case answers.secretFiles && len(doc.SecretFiles) == 0:
		return reported("Services were not started", "This review asks about no secret files.",
			start("--allow-secret-files", "--restart-uses", answers.restartUses))
	case answers.restartUses && len(doc.RestartUses) == 0:
		return reported("Services were not started", "This review restarts no dependencies.",
			start("--restart-uses", "--allow-secret-files", answers.secretFiles))
	}
	return nil
}
