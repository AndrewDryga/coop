package box

import (
	"fmt"
	"strings"

	"github.com/AndrewDryga/coop/internal/project"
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
// as an open box reaching it gains nothing it lacked.

// ownServe is this box's side of its project's own dev server.
type ownServe struct {
	// reach is each serve port this box reaches in the serve box, at its stable host port. It is
	// empty in the box that holds any of those ports: that box is the serve box.
	reach []UsePort
	// filtered is this box's network mode, which picks the network it joins.
	filtered bool
	// urls sets COOP_SERVE_URL_<port> for reach: a box that publishes nothing has no serve plan to
	// set them.
	urls bool
	// reached is whether planUsesLinks planned the network; running, whether the serve box was on
	// it when this box started.
	reached, running bool
}

// ownServeFor is the ownServe of a box of checkout repo whose project declares ports, of which it
// holds served on their stable host ports itself. A dev server's port is reached at the same host
// port the serve box publishes: project.HostPort of this checkout, so a fork reaches its own.
func ownServeFor(repo string, ports, served []int, filtered, serve bool) ownServe {
	own := ownServe{filtered: filtered, urls: !serve}
	if len(served) > 0 {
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

// note tells the agent whether this project's dev server runs, and where this box reaches it.
func (o ownServe) note() string {
	if len(o.reach) == 0 {
		return ""
	}
	urls := make([]string, 0, len(o.reach))
	for _, port := range o.reach {
		urls = append(urls, fmt.Sprintf("%s (its port %d, in COOP_SERVE_URL_%d)", port.URL(), port.Port, port.Port))
	}
	list := strings.Join(urls, ", ")
	switch {
	case !o.reached:
		return fmt.Sprintf("\nThis box can't reach this project's dev server at %s.\n", list)
	case o.running:
		return fmt.Sprintf("\nThis project's dev server runs in another box. This box reaches it at the URL a browser on the host uses: %s. "+
			"Check your changes there, since it reloads them, instead of starting a second dev server.\n", list)
	case o.filtered:
		return fmt.Sprintf("\nThis project's dev server is not running in a filtered box, so %s does not answer here. "+
			"Once it runs filtered, it answers at that URL with no restart of this box.\n", list)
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
