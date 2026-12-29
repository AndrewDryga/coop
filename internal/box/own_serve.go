package box

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// A project's other boxes reach its own dev server, the one in the box that holds its stable serve
// ports (coop up --serve's), the way a uses: consumer reaches a producer: over a private network
// that box joins at the fixed address, at localhost:<host port>, the URL the host browser uses. No
// approval names it, because the ports are the project's own serve.ports on its own checkout, and
// only this checkout's boxes join the network.
//
// The network is one per checkout and network mode. A filtered box meets only a serve box that is
// filtered too: an open dev server runs code the agent can edit with no network limits, so reaching
// one would let a filtered agent drive its own code past its rules. A filtered serve box joins both,
// as an open box reaching it gains nothing it lacked. A network goes once its last box ends
// (usesLinks.release), or with its checkout (ReapGoneCheckouts).

// ownServe is this box's side of its project's own dev server.
type ownServe struct {
	// reach is each serve port this box reaches in the serve box, at its stable host port. It is
	// empty in a box that holds any of those ports itself.
	reach []UsePort
	// filtered is this box's network mode, which picks the network it joins.
	filtered bool
	// urls sets COOP_SERVE_URL_<port> for reach: a box that publishes nothing has no serve plan to
	// set them.
	urls bool
	// standby is each serve port an editor session's box publishes on a private bind, and session
	// that session's supervisor: the box serves the other boxes only while the session names it
	// (ownServeHold).
	standby []int
	session string
	// reached is whether planUsesLinks planned the network; running, whether the serve box was on
	// it when this box started; answering, whether, when it was not, something on the host answered
	// at the URL: a dev server this box can't reach.
	reached, running, answering bool
}

// ownServeFor is the ownServe of a box of checkout repo whose project declares ports and whose own
// publication is plan. A dev server's port is reached at the same host port the serve box
// publishes: project.HostPort of this checkout, so a fork reaches its own.
//
// A box that holds a port reaches none: on its stable host port it is the serve box, and in an
// editor session that holds the stable port for it, it is the dev server the session's link
// reaches. Such an editor box is on standby: a session's warm boxes all publish at once and would
// race for the one fixed address, and the session moves its link between them, so each waits on
// the networks at an address Docker picks, and the session moves the fixed one to the box its link
// points at (ownServeHold).
//
// A box beside the dev server (RunSpec.besideDevServer) publishes its own server on a private port,
// and reaches the dev server like a box that publishes nothing.
func ownServeFor(repo string, ports []int, plan []servePublication, filtered, serve bool) ownServe {
	own := ownServe{filtered: filtered, urls: !serve}
	if slices.ContainsFunc(plan, func(s servePublication) bool { return s.Published && !s.Beside && (s.Bind == 0 || !s.HostTaken) }) {
		for _, s := range plan {
			if s.Published && s.Bind != 0 {
				own.standby = append(own.standby, s.Port)
			}
		}
		return own
	}
	for _, port := range ports {
		own.reach = append(own.reach, UsePort{ServePort: project.ServePort{Port: port}, HostPort: project.HostPort(repo, port)})
	}
	return own
}

// ownServeConsumer is the consumer key of this checkout's own serve network for one mode. It is no
// path, so no uses: approval names that network, and its label never matches a checkout; coop down
// still finds the network by its producer label, which is the checkout.
func ownServeConsumer(repo string, filtered bool) string {
	if filtered {
		return repo + "\x00serve-filtered"
	}
	return repo + "\x00serve-open"
}

// ownServeAnswers reports whether something on the host accepts a connection on port; tests replace it.
var ownServeAnswers = func(port int) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// env is the COOP_SERVE_URL_<port> variables a box that publishes nothing gets for its project's
// dev server.
func (o ownServe) env() []string {
	if !o.urls {
		return nil
	}
	var args []string
	for _, port := range o.reach {
		args = append(args, "-e", fmt.Sprintf("COOP_SERVE_URL_%d=%s", port.Port, port.URL()))
	}
	return args
}

// ownForwarded is the project's own serve ports this box forwards: the ones its route grants, so
// never 53 or one past the gateway's bound.
func (l usesLinks) ownForwarded() []UsePort {
	if l.appleOwn != nil {
		return l.appleOwn
	}
	i := slices.IndexFunc(l.consumes, func(link usesConsumerLink) bool { return link.name == "" })
	if i < 0 {
		return nil
	}
	producers, _ := l.routes()
	address := l.consumes[i].network.producer()
	j := slices.IndexFunc(producers, func(route networkgateway.UsesRoute) bool { return route.Network.Addr() == address })
	var out []UsePort
	for _, port := range l.consumes[i].ports {
		if j >= 0 && slices.Contains(producers[j].Ports, port.Port) {
			out = append(out, port)
		}
	}
	return out
}

// ownNote tells the agent whether this project's dev server runs, and where this box reaches it.
func (l usesLinks) ownNote() string {
	o := l.own
	ports := o.reach
	if o.reached {
		ports = l.ownForwarded()
	}
	if len(ports) == 0 {
		return ""
	}
	urls := make([]string, 0, len(ports))
	for _, port := range ports {
		urls = append(urls, fmt.Sprintf("%s (its port %d, in COOP_SERVE_URL_%d)", port.URL(), port.Port, port.Port))
	}
	list := strings.Join(urls, ", ")
	switch {
	case !o.reached:
		return fmt.Sprintf("\nThis box can't reach this project's dev server at %s.\n", list)
	case o.running:
		return fmt.Sprintf("\nThis project's dev server runs in another box. This box reaches it at the URL a browser on the host uses: %s. "+
			"Check your changes there instead of starting a second dev server.\n", list)
	case o.answering && o.filtered:
		return fmt.Sprintf("\nThis project's dev server answers on the host at %s, but this box can't reach it: "+
			"a filtered box reaches only a dev server that runs filtered too.\n", list)
	case o.answering:
		return fmt.Sprintf("\nThis project's dev server answers on the host at %s, but this box can't reach it.\n", list)
	default:
		return fmt.Sprintf("\nThis project's dev server is not running, so %s does not answer here. "+
			"Once it runs, it answers at that URL with no restart of this box.\n", list)
	}
}

// ownServeModes are the network modes whose boxes a serve box of this mode serves: a filtered serve
// box serves both, an open one only open boxes.
func ownServeModes(filtered bool) []bool {
	if filtered {
		return []bool{false, true}
	}
	return []bool{false}
}

// An editor session's boxes take turns at the fixed address. The session's supervisor knows which
// box its browser link reaches while that box serves, and names it, by the process that runs it, in
// a file only Coop on the host writes (SetOwnServeHolder). Each box on standby polls that file,
// moves itself to the fixed address while it is named, and back to one Docker picks once it is not.
// A box never takes the address from another box: a session's box waits for it, and coop up --serve's
// waits a few polls for a session's box to leave it (ownServeHandoffWait).

// ownServeHoldPoll is how often a box on standby reads whether its session names it.
var ownServeHoldPoll = 2 * time.Second

// ownServeHandoffWait bounds how long a serving box waits for a session's box to leave the fixed
// address: a few polls and the Docker calls of the move.
var ownServeHandoffWait = 15 * time.Second

// ownServeAddressHeld reports whether a container is at network's fixed address.
func ownServeAddressHeld(ctx context.Context, d interface {
	NetworkMembers(context.Context, string) (map[string]netip.Addr, error)
}, network usesNetwork) bool {
	members, err := d.NetworkMembers(ctx, network.name)
	return err == nil && slices.Contains(slices.Collect(maps.Values(members)), network.producer())
}

// ownServeHolderPath is the file that names the box of supervisor's session that holds the address.
func ownServeHolderPath(supervisor string) (string, error) {
	if supervisor == "" || strings.ContainsAny(supervisor, `/\.`) {
		return "", errors.New("invalid editor session id")
	}
	state, err := config.StateHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(state, "coop", "uses", "serve-holders", supervisor), nil
}

// SetOwnServeHolder names the box, by the pid of the coop process that runs it, that serves this
// editor session's project to its other boxes; 0 names none and removes the file.
func SetOwnServeHolder(supervisor string, pid int) error {
	path, err := ownServeHolderPath(supervisor)
	if err != nil {
		return err
	}
	if pid == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return config.WriteCacheFile(path, []byte(strconv.Itoa(pid)+"\n"))
}

// ownServeNamed reports whether supervisor's session names this process's box.
func ownServeNamed(supervisor string) bool {
	path, err := ownServeHolderPath(supervisor)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	return err == nil && pid == os.Getpid()
}

// ownServeHold moves a standby box to its own-serve networks' fixed address while its session
// names it. It starts once the box has joined them, and release ends it.
type ownServeHold struct {
	session  string
	networks []usesNetwork

	mu   sync.Mutex
	stop context.CancelFunc
	done chan struct{}
}

// start follows the session's choice for the box whose network namespace ref owns, through d.
func (h *ownServeHold) start(d usesConnector, ref runtime.DockerRef) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.stop, h.done = cancel, make(chan struct{})
	go func() {
		defer close(h.done)
		tick := time.NewTicker(ownServeHoldPoll)
		defer tick.Stop()
		held, settled := false, true
		joined := map[string]bool{}
		for {
			if named := ownServeNamed(h.session); named != held || !settled {
				held, settled = named, h.move(ctx, d, ref, named, joined)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
}

// end stops following, once the box has ended.
func (h *ownServeHold) end() {
	if h == nil {
		return
	}
	h.mu.Lock()
	stop, done := h.stop, h.done
	h.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
}

// move puts the box at each network's fixed address (hold) or at one Docker picks, and reports
// whether every network is as asked, so a move cut short (another box still leaving the address,
// or a failed Docker call) is tried again on the next poll. joined holds the networks the box has
// been seen on: a network it never joined is left alone, since only a network it planned and joined
// is one its gateway's routes name, but one it fell off in a failed move is joined again. Docker
// cannot change a container's address on a network, so the box leaves the network and joins again.
func (h *ownServeHold) move(ctx context.Context, d usesConnector, ref runtime.DockerRef, hold bool, joined map[string]bool) bool {
	settled := true
	for _, network := range h.networks {
		members, err := d.NetworkMembers(ctx, network.name)
		if err != nil {
			settled = false
			continue
		}
		address, on := members[ref.ID]
		switch {
		case !on && !joined[network.name]:
			continue
		case !on:
			if d.ConnectNetworkAt(ctx, network.name, ref, netip.Addr{}) != nil {
				settled = false
			} else if hold {
				settled = false // at a standby address now; the next poll moves it
			}
			continue
		case (address == network.producer()) == hold:
			joined[network.name] = true
			continue
		case hold && slices.Contains(slices.Collect(maps.Values(members)), network.producer()):
			joined[network.name] = true
			settled = false // another box still serves here
			continue
		}
		joined[network.name] = true
		if err := d.DisconnectNetwork(ctx, network.name, ref); err != nil {
			settled = false
			continue
		}
		at, aliases := netip.Addr{}, []string(nil)
		if hold {
			at, aliases = network.producer(), []string{usesProducerAlias}
		}
		if err := d.ConnectNetworkAt(ctx, network.name, ref, at, aliases...); err != nil {
			settled = false
			if hold {
				_ = d.ConnectNetworkAt(ctx, network.name, ref, netip.Addr{}) // back to standby
			}
		}
	}
	return settled
}
