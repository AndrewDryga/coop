package box

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkgateway"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func appleServiceHosts(ctx context.Context, rt runtime.Runtime, repo, file, owner, network string) (map[string]string, error) {
	rows, err := rt.AppleResources(ctx, "container", false, map[string]string{
		composeProjectLabel:    ComposeProjectFor(repo, owner),
		composeWorkingDirLabel: filepath.Clean(filepath.Dir(file)),
		composeOneoffLabel:     "False",
	})
	if err != nil {
		return nil, err
	}
	hosts := map[string]string{}
	for _, row := range rows {
		service := row.Configuration.Labels[composeServiceLabel]
		if service == "" || hosts[service] != "" {
			return nil, errors.New("ambiguous service container")
		}
		if !slices.ContainsFunc(row.Status.Networks, func(n struct{ Network, IPv4Address, IPv4Gateway string }) bool { return n.Network == network }) {
			continue
		}
		ip, err := row.Address(network)
		if err != nil {
			return nil, err
		}
		hosts[service] = ip.String()
		if aliases := row.Configuration.Labels["coop.apple.aliases"]; aliases != "" {
			for _, alias := range strings.Split(aliases, ",") {
				if prior := hosts[alias]; prior != "" && prior != ip.String() {
					return nil, errors.New("ambiguous Apple service alias")
				}
				hosts[alias] = ip.String()
			}
		}
	}
	return hosts, nil
}

func appendAppleHosts(spec *RunSpec, dir string, hosts map[string]string) (string, error) {
	if len(hosts) == 0 {
		return "", nil
	}
	for i, arg := range spec.ExtraArgs {
		if i == 0 || spec.ExtraArgs[i-1] != "-v" || !strings.HasSuffix(arg, ":/etc/hosts:ro") {
			continue
		}
		// The generated credential pins and the approved services share one hosts file.
		if spec.native == nil || !slices.Contains(spec.native.publicFiles, strings.TrimSuffix(arg, ":/etc/hosts:ro")) {
			return "", errors.New("unexpected Apple Container hosts file")
		}
		for _, pin := range spec.native.pins {
			if _, ok := hosts[pin]; ok {
				return "", errors.New("service name conflicts with a credential route")
			}
			hosts[pin] = "127.0.0.1"
		}
		path, err := appleHosts(dir, hosts)
		if err != nil {
			return "", err
		}
		spec.ExtraArgs[i] = path + ":/etc/hosts:ro"
		return path, nil
	}
	name, err := appleHosts(dir, hosts)
	if err != nil {
		return "", err
	}
	spec.ExtraArgs = append(spec.ExtraArgs, "-v", name+":/etc/hosts:ro")
	return name, nil
}

// Only a frozen policy can attach an interface to a filtered box. Bind the
// finished firewall to the same kernel argument as the filesystem inventory.
func (a *appleAdmission) firewall(ctx context.Context, rt runtime.Runtime, policy egress.Snapshot, network string, hosts map[string]string) error {
	if a == nil {
		return errors.New("an Apple network interface requires early VM admission")
	}
	addrs := map[string]netip.Addr{}
	for name, addr := range hosts {
		ip, err := netip.ParseAddr(addr)
		if err != nil {
			return err
		}
		addrs[name] = ip
	}
	bindings, _, err := filteredServiceGrants(serviceGrants(policy), slices.Sorted(maps.Keys(hosts)), addrs, network)
	if err != nil {
		return err
	}
	extra, err := appleProtected(ctx, rt)
	if err != nil {
		return err
	}
	a.protected = extra
	for _, b := range bindings {
		a.services = append(a.services, networkstate.ServiceAddress{Name: b.Name, RuleID: b.RuleID, Address: b.Address})
	}
	rules, err := networkgateway.AppleRules(policy, bindings, extra)
	if err != nil {
		return err
	}
	if len(policy.TLSPorts()) > 0 {
		if err = a.update("Direct", true); err != nil {
			return err
		}
	}
	return a.update("Rules", rules)
}

func (a *appleAdmission) update(key string, value any) error {
	path := filepath.Join(a.dir, "policy")
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var request map[string]json.RawMessage
	if err = json.Unmarshal(body, &request); err != nil {
		return err
	}
	request[key], err = json.Marshal(value)
	if err != nil {
		return err
	}
	body, err = json.Marshal(request)
	if err != nil {
		return err
	}
	if err = os.WriteFile(path, body, 0600); err != nil {
		return err
	}
	for i, arg := range a.options {
		if strings.HasPrefix(arg, "coop.policy=") {
			a.options[i] = fmt.Sprintf("coop.policy=%x", sha256.Sum256(body))
			return nil
		}
	}
	return errors.New("missing VM admission digest")
}

func needsAppleIP(policy *egress.Snapshot) bool {
	return policy != nil && (len(policy.TLSPorts()) != 0 || slices.ContainsFunc(policy.Grants, func(g egress.Grant) bool { return g.Rule.To.CIDR != "" || g.Rule.To.Service != "" }))
}

func appleAliases(s serviceSpec) []string {
	networks, _ := s.Networks.(map[string]any)
	options, _ := networks["default"].(map[string]any)
	names, _ := options["aliases"].([]any)
	var result []string
	for _, name := range names {
		result = append(result, fmt.Sprint(name))
	}
	return result
}

// Only peers on the new run's host-only network may exchange packets.
// The Mac may have more than one local address on the same prefix.
func appleServiceFirewall(prefix netip.Prefix, gateway netip.Addr) (string, error) {
	local, err := filteredHostAddresses()
	if err != nil {
		return "", err
	}
	if !gateway.Is4() || !prefix.Contains(gateway) || !prefix.Addr().IsPrivate() {
		return "", errors.New("unexpected Apple service subnet")
	}
	blocked := []string{gateway.String()}
	for _, p := range local {
		if prefix.Contains(p.Addr()) && !slices.Contains(blocked, p.Addr().String()) {
			blocked = append(blocked, p.Addr().String())
		}
	}
	return fmt.Sprintf("table inet coop_net {\n"+
		" chain input { type filter hook input priority 0; policy drop; iifname \"lo\" accept; ip saddr { %s } drop; ip saddr %s accept; }\n"+
		" chain output { type filter hook output priority 0; policy drop; oifname \"lo\" accept; ip daddr 127.0.0.53 tcp dport { 53, 41441 } ct status dnat accept; ip daddr 127.0.0.53 udp dport 53 ct status dnat accept; ip daddr { %s } reject; ip daddr %s accept; counter reject; }\n}\n",
		strings.Join(blocked, ", "), prefix.Masked(), strings.Join(blocked, ", "), prefix.Masked()), nil
}

func appleProtected(ctx context.Context, rt runtime.Runtime) ([]netip.Prefix, error) {
	extra, err := filteredHostAddresses()
	if err != nil {
		return nil, err
	}
	nets, err := rt.AppleResources(ctx, "network", true, nil)
	if err != nil {
		return nil, err
	}
	for _, row := range nets {
		p, err := netip.ParsePrefix(row.Status.IPv4Subnet)
		if err != nil {
			return nil, errors.New("unknown Apple network range")
		}
		extra = append(extra, p)
	}
	return extra, nil
}
