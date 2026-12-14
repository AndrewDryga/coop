package box

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/networkgateway"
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
// reaches. Such an editor box does not serve the other boxes: a session's warm boxes all publish
// at once and would race for the one fixed address, which a filtered box refuses to start without,
// and the session moves its link between them.
func ownServeFor(repo string, ports []int, plan []servePublication, filtered, serve bool) ownServe {
	own := ownServe{filtered: filtered, urls: !serve}
	if slices.ContainsFunc(plan, func(s servePublication) bool { return s.Published && (s.Bind == 0 || !s.HostTaken) }) {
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
