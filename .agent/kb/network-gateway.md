---
name: network-gateway
description: the two helper containers that enforce a filtered run — controller (nftables) and guard (SNI/DNS) — how the helper image is built, what observation actually measures, and how cleanup seals a receipt
subsystem: networking
sources: [internal/runtime/docker.go, internal/runtime/docker_objects.go, internal/networkstate/execution_transitions.go, internal/runtime/docker_volume.go, internal/runtime/volume_exposure.go, internal/networkgateway/native_broker.go, internal/networkgateway/open_broker.go, internal/networkgateway/controller.go, internal/networkgateway/guard.go, internal/networkgateway/hello.go, internal/networkgateway/destination_linux.go, internal/networkgateway/resolver.go, internal/networkgateway/envoy.go, internal/networkgateway/proxy.go, internal/networkgateway/service.go, internal/networkgateway/credential_broker.go, internal/networkgateway/ssh_route.go, internal/networkgateway/collector.go, internal/networkgateway/kernel_events.go, internal/networkgateway/clock.go, internal/networkgateway/clock_linux.go, internal/networkgateway/control.go, internal/networkgateway/identity.go, internal/networkgateway/observe.go, internal/networkgateway/alerts.go, internal/gatewayimage/image.go, internal/gatewayimage/image_test.go, internal/gatewayimage/Dockerfile, tools/gennetimage/main.go, cmd/coop-net/main.go, internal/box/filtered_launch.go, internal/box/filtered_cleanup.go, internal/box/launch_sections.go, internal/runtime/docker_lifecycle.go, internal/box/network_setup.go, internal/box/network_recover.go, internal/cli/boxsweep.go, internal/cli/net_cmd.go, internal/forkctl/host.go, internal/box/native_account.go, internal/cli/project_build.go, internal/networkgateway/sockets.go, internal/networkgateway/uses_routes.go, internal/cli/tempreap.go]
updated: 2026-12-28
---

A filtered run adds two helper containers from one pinned image, both running `coop-net`
(`cmd/coop-net/main.go`), and puts the agent in the controller's network namespace.

Network helpers are fresh per run: `ReadLaunchConfig` loads their authority at process
startup and `NewController`/`NewGuard` clone that policy. A generic READY pool would need an
explicit activation and custody-transfer protocol; swapping a configuration file is insufficient.
`runBox` already overlaps `prepareRuntime` with filesystem admission. Measure the join
critical path before treating helper preparation time as time a warm pool could save.

Private helper IPC/observation uses protocol2 and kernel-qualified boot-clock coordinates.
`OpenBootClock` pins the reading thread and verifies its current/child namespaces agree with
the process leader's before and after reading bounded, canonical `timens_offsets`. Namespace
inodes stay provenance; different namespaces are peer-compatible only on the same boot with
verified zero boottime offsets. Missing proof, nonzero cross-namespace offsets and changed
run/epoch/policy remain denied. Local component domains and the host's pinned guard observations
still require exact identity. This fixes runtimes that isolate helper time namespaces without
changing their clock values; it is not a repair of the unexplained native Claude account stop.

The native broker chooses its permanent first denial while holding the snapshot comparison
mutex, clears retained access there, then tears down streams outside the mutex. Every stop
caller uses that same latch, so slow cleanup cannot admit a newer valid snapshot or replace
the initiating credential-free diagnostic with a later lifecycle reason. A read that only ran out
of time is not a denial and does not latch inside the last lease (see native-broker-lease-reads).

The `health_enforcer` alert is critical at once when the controller answers "not enforcing" or a
socket is outside the capture. `controller_observation_unavailable` (one counters call past its
500 ms `KernelSampleTimeout`) waits the same 3 s as the other layers: alerts drive no enforcement,
and one loaded run missed a single sample in 388 while the kernel enforced throughout.

Before starting each role, `verifyContainer` compares the requested memory, process,
CPU and shared memory limits with Docker's `HostConfig`. Omitted limits allow runtime
defaults. Inspection confirms configured limits, not aggregate usage across projects.

**Controller** — UID `0:65532`, `CAP_ADD NET_ADMIN` and nothing else, on the bridge (`helperOptions`
in box/filtered_launch.go, re-checked by `verifyContainer`). It owns nftables table `coop_net`
(`Controller.initialRules` in networkgateway/controller.go): a nat/output `capture` chain redirects
the agent's (the host-selected non-root `skuid`: native Linux user UID, or 1000 on Docker Desktop)
TCP on every port the policy grants TLS on — `tcp dport { 443, 853, … }` — to the guard's `:15443`,
and 53 tcp+udp to its `:15353`; a filter/output chain drops by default. A policy with no `tls` grant
renders NO redirect rule at all (an empty nft set is a syntax error, and a default one would be an
invention). Its order is the contract (`initialRules` in `controller.go`): Docker's resolver address
127.0.0.11 is refused first, counted as `protected_agent` (port 53 there never reaches the filter,
because the capture rewrote it to the guard; see restricted-networking), then the agent's OWN
loopback is accepted (`oifname "lo"` plus `ip daddr 127.0.0.0/8`, so a test server on 127.0.0.1:3000
is not an attempt on a protected address), then an approved `service:` grant's one container
address, THEN the `protected4` interval set, then every other grant, then the deny. `protected4` is
host addresses, loopback, link-local, metadata AND every subnet/gateway the Docker daemon reports at
launch (`filteredProtectedAddresses` in box/filtered.go) — without that half, a granted
`cidr: 172.17.0.0/16` would reach sibling containers and other sessions' boxes. Being the namespace
owner it also publishes `serve.ports` (`validServePorts`, rendered in `initialRules`), and their
ingress rule matches ONLY the bridge gateway address host-published traffic is NAT'd from, so a
sibling container cannot reach a served port. The `uses:` routes (`uses_routes.go`,
`LaunchConfig.UsesProducers`/`UsesConsumers`) render beside the service grants, before both
protected drops: out to a producer's one /32 on the mapped ports (agent skuid), in from the lower
half of a consumer's pair subnet (Docker's `--ip-range`, where consumer boxes get addresses) to the
mapped serve ports, replies by conntrack only. `validUsesRoutes` pins each to where a pair network
puts it: a producer at the last usable address of a protected IPv4 subnet of /8../29 and never a
protected /32 (host addresses, bridge gateways), a consumer exactly that subnet's lower half; no
producer port 53 (the capture would take it), and consumer ports within `Serve`. The guard's
`boundary.captured` accounts for those sockets. Leases are relative kernel timeouts: the controller
reserves the whole 250 ms commit budget plus a 20 ms tick allowance out of every TTL and returns the
conservative lower bound to the guard (`leaseRules`), so a slow kernel commit can never extend DNS
authority. The controller commits ONE lease at a time and answers every concurrent request
`gateway_lease_capacity` (`control.go`) — contention, not a verdict — so the guard and every
credential broker admit through the same `admitLease` (`guard.go`): wait their turn within the
admission budget, and refresh an answer inside the commit margin once. Waiting is a queue inside
the guard process (`ControllerClient.turn`): asking again on a timer let a burst fill the
controller's 64 lease connections, and it drops the ones above that. (The broker once skipped
both, and a client opening its MCP servers beside its model call lost one of them to a spurious
`credential_broker_upstream_unavailable`.) The resolver asks once more, after a second, when an
answer arrives already expired: a caching upstream serves a record at TTL 0 at the end of its life
(Akamai's 20 s records through 1.1.1.1), which no lease can use.

**Guard** — UID `65532:65532`, capless, read-only rootfs, sharing the controller's namespace
(`helperOptions` again). It terminates nothing: it reads the connection's ORIGINAL destination
before any byte (`SO_ORIGINAL_DST` through a raw `getsockopt`, `readOriginalDestination` in
destination_linux.go), parses the ClientHello for SNI, refuses every ECH offer including empty and
GREASE ones (`Inspect` in hello.go), then replays the original bytes to Envoy over a private
filesystem socket with a PROXY v2 header carrying the validated destination AND port plus a
`PP2_TYPE_UNIQUE_ID` correlation TLV (`ProxyHeader` in proxy.go). Envoy's `original_dst` cluster
dials exactly that address:port — there is no `upstream_port_override` any more, so the port cannot
come from anywhere but the kernel. Its DNS side admits the NAME alone (`AdmitsName`, never a port: a
client must resolve before the kernel can record which granted port it dialed), then resolves
upstream over DoH to a pinned peer. A flow has two clocks that must never be crossed: the ADMISSION
budget (`GuardAdmissionTimeout`, 10 s — inspection, resolution, lease, private dial, replay) and the
flow's LIFETIME (the guard's own context). `forwardTLS(flow, admission, …)` takes both, and only
`flow` may close the private leg. Until 2026-09-18 the close was armed on the admission context, so
every guarded TLS flow died 10 s after admission — long streamed model responses were cut mid-body
and retried forever (`TestGuardFlowOutlivesTheAdmissionBudget`,
`TestServiceProxyFlowOutlivesTheAdmissionBudget`).

Envoy's private admin readiness check has a 750 ms deadline. A timeout during a run makes
readiness unavailable. Startup still requires readiness. The host watches guard liveness while
forwarding health is degraded, so it can retain observations through the recovery window. A valid
reply restores readiness and resets the count. `envoyAdminTimeoutLimit` timeouts in a row (180, three
minutes of one-a-second checks, `envoyAdminPatience`) end the guard; a failed admin reply or an
observed child exit ends it at once. Probes grant no forwarding authority. The controller heartbeat and policy checks continue during the retry window.
The terminal observation records a fixed proxy stop reason so `coop net inspect` can tell a repeated
timeout from a failed admin check or an observed exit. Until 2026-12-11 the third timeout ended the
guard: within four minutes that day a coop loop box and an immersive-server dev server (run
`9b0bacec`, 20 minutes old, the host awake per `pmset -g log`) ended with `envoy_admin_timeout`, and
two more coop boxes stopped at the same minute, so a loaded host, not one hung proxy, held the admin
replies back. Checks are counted rather than timed, so a sleep adds none. The host's message for a
run its watch ends names `coop net inspect <run>` (`gatewayLivenessLost`). The controller's own
4 s `HeartbeatTimeout` on the guard's heartbeat is the next tight bound a stall can reach; it was
not changed (`TestEnvoyHealthWatchRetriesConsecutiveTimeouts`).

The host's watch (`filteredExecution.watch`) runs `coop-net watch` in the guard once a second, with a
6 s deadline per probe. It sorts each failed probe by who failed. If `coop-net watch` ran and found the
guard down, it exits `networkgateway.WatchDownStatus` (3); that, or a guard Docker reports as not
running, counts toward three failures in a row. Anything else is Docker's side: the probe's deadline,
`runtime.ErrDockerUnanswered` when ExecRead's inspect failed, or a client that failed with another
status (`runtime.ExitStatus`, usually 1). Those end the run only once probes have failed for
`gatewayDockerPatience` (3 min). A loaded host can leave Docker that slow
for a minute or more: on 2026-11-30 the old three-strike rule ended a working editor box six times
in an hour. Waiting is safe because the watch grants nothing. The kernel refuses what the guard has
not admitted, and leases expire in nft. A gateway image from before this status existed exits 1 for a
down guard, so it gets the patience window too; the image is pinned per release, so that never
happens in practice (`TestFilteredSlowDockerDoesNotEndHealthyWork`,
`TestFilteredWatchEndsTheRunOnThreeReportedFailures`, `TestFilteredWatchGivesDockerThreeMinutesAwake`,
`TestFilteredWatchCountsOnlyTheGatewaysOwnDownStatus`).

Inside the guard, `coop-net watch` asks the guard's readiness socket with the control exchange's
own 2 s `ControlTimeout`. Until 2026-12-14 a reply that did not come within it also exited 3, so a
host at load average 30-50 ended immersive-server's dev server three times in an hour ("failed 5 (or
9) liveness checks in a row") while its guard was alive. `exchange` now returns
`controlUnanswered` when its deadline or its caller's cancellation ended a step, or when the reply came
later than `ControlTimeout`: it still reads and unwraps as `enforcement_unavailable`, so the
heartbeat, leases and readiness fail closed as before, and only `coop-net watch` exits 1 for it, which
the host gives its patience. A refusal still exits 3: no socket, a closed connection, a not-ready or
foreign reply. A guard that is really stuck is still caught within seconds by the controller, which
stops when the guard's heartbeat is 4 s late (`HeartbeatTimeout`) and so stops the guard
(`TestControlExchangeTellsATimeoutFromARefusal`).

The patience is the host's run time, not the night's. Go's monotonic clock, which times it and the
watch's tick and probe deadline, stops while the host sleeps: it is `mach_absolute_time` on darwin
(`nanotime_trampoline` in the runtime's `sys_darwin_*.s`; `clock_gettime(3)` says it does not
increment while asleep) and `CLOCK_MONOTONIC` on linux (`clock_gettime(2)`: it does not count a
suspension). Only the wall clock (`CLOCK_REALTIME`) runs on. On 2026-12-11 every filtered box of an
editor session ended 7 s after a six-hour sleep ("failed 21 liveness checks in a row", about 3
minutes of turns): Docker (OrbStack) left probes unanswered in moments around the sleep while co:op
ran, and the watch added them up. Which moments was not measured; going to sleep, dark wakes and the
first seconds after the wake are the likely ones. The watch now reads the wall clock after each probe
as Unix nanoseconds (`filteredExecution.wallClock`, nil for the host's). It is an int64 so the watch
cannot compare two `time.Now` readings with `Sub`, which would use the monotonic reading and bring
the bug back. A gap of more than 26 s between two readings is a sleep; that threshold is twice the
longest awake turn (tick + two `filteredTopologyTimeout` + probe deadline, about 13 s). A sleep
restarts `failingSince` and the unanswered count and leaves the reported count alone; a wall clock
set back is no sleep. Each wake gets the full 3 minutes, whether or not a clock stood still
(`TestFilteredWatchOutlivesAHostThatSlept`, `TestFilteredWatchGivesDockerThreeMinutesAwake`:
synctest bubbles with a wall clock moved alone). The real sleep has not been reproduced by an agent:
that needs the owner's Mac put to sleep.

Filtered project services use the same guard through a second, bounded listener on `:15444`.
Compose puts only the approved service closure on an internal network and points standard HTTPS
proxy variables at the controller's `coop-gateway` alias. The controller admits that listener only
from the closure's fixed addresses. CONNECT names outside the frozen TLS policy are refused; an
allowed CONNECT receives `200`, then the guard parses the actual ClientHello and requires its SNI
and rule identity to match before using the ordinary resolver, lease, Envoy and observation path.
Direct service traffic cannot bypass the proxy because the Docker network itself is internal.

Brokered credentials use the guard too (`credential_broker.go`): one loopback listener per route of
the run's plan, `CredentialBrokerAddress(i)` = 15580+i, each holding only its own route's substitute
and credential (`CredentialBrokerSecrets` v2, bound to the run and gateway epoch and to each route
by name; substitutes must differ). A route's kind decides its shape — four of them: `provider` is one POST endpoint
with a 30 s response-header timeout; `mcp-sse` is the legacy transport (GET the stream's own path,
POST any clean path of that ONE host, since the server names its endpoint at runtime);
`download` carries public bytes with NO credential at all, on exact method+path+query lines
(`Allow`), refusing any credential the box brings; `mcp` is one streamable-HTTP endpoint — exact path,
POST/GET/DELETE, one secret header (any lower-case name HTTP, a proxy or the MCP protocol does not
own — `mcpSecretHeader`, which also refuses `x-forwarded-for`/`forwarded` because the proxy appends
to those AFTER the director sets the credential — after a literal prefix of at most 64 bytes;
`MCPSecretHeader` is the same judgment exported so the HOST refuses such a header first, by server
name), no query — with NO header
timeout, because a server answering a tool call with JSON sends headers only when the tool finishes
and a 502 makes the agent retry a mutation. A
request must fit its route's endpoint (`CredentialBrokerRoute.Admits`: method; a path already clean
— no dot segment, doubled slash or second encoding an upstream could normalize into a sibling
endpoint, and a trailing slash only as an exact route's own path (MCP endpoints like `/mcp/`) —
equal to or under the route's; a query only where the adapter declared one) and name its
own listener in `Host`, so a capability presented to another route's listener is refused before
any upstream dial; the key is injected on the route's fixed upstream through the ordinary
lease/Envoy path.

A run with approved SSH access (`LaunchConfig.SSHDestinations`, from box.ssh and `--ssh`) gets a
third guard listener, the SSH route on `127.0.0.1:15422` (`ssh_route.go`), which the box's
`ProxyCommand` reaches with one `CONNECT host:port`. It is no egress rule and no DNS grant: the name
must be one canonical destination (an address literal is `ssh_address_literal`), each name has its
own private resolver, the guard drops non-public answers, and the controller leases only through
`AdmitSSH` (listed host and port, `PublicAnswer` again) — three layers, so a live mutation must open
all of them before an unapproved host is reached. Admission happens BEFORE the `200`, so socat
prints the refusal's status line (`403 coop: gitlab.com:22 is not in box.ssh`). Admitted flows go to
Envoy's `guarded_ssh` (`/private/ssh.sock`): the same PROXY header and cluster as `guarded_tls`, no
`tls_inspector`, and the same access-log line through a YAML anchor (the log-format test counts
one `inline_string`). The controller's input chain lets in established replies from each SSH
destination's port, which no TLS grant names. The resolver refuses a mixed public/private answer
whole, as it does for TLS. Refusals are `ssh_denied` with the CONNECT's port; flows are
`Transport: ssh`, `NameSource: connect` (`networkreport.WorkloadNamed`). A GitHub sign-in with an
unknown key never asks the agent to sign (the server refuses the key at its query), so the live
proof of reaching the pinned server is the proxy's allowed bind (`make ssh-route-e2e`).

Facts the code cannot say twice, all still true:

- A packet the kernel answers on its own carries no socket owner, so `meta skuid` cannot match it.
  That covers a closed port's reset or ICMP error and the ICMP error that a `reject` rule itself
  sends. Until 2026-11-04 the closing `denied_service` drop discarded them all, so a closed local
  port and every rejected destination hung until the client's timeout, and each reject added a
  service drop and SYN retransmits to the counts. Two output rules now accept just those answers,
  and only on `lo`, so blocked traffic fails at once with `No route to host` and counts fewer
  packets for one attempt. IPv6 is still dropped wholesale, and the agent's own IPv6 is rejected by
  rule, so `::1` needs its own handling: the kernel's ICMPv6 error is accepted on `lo` in both the
  output and input chains (input drops IPv6 before its `lo` accept), and agent TCP to `::1` is
  rejected with a reset instead. The ICMPv6 error alone cost a SYN retransmit (about 1 s): it is
  generated inside `connect()` while the socket is locked and is discarded, whereas a reset is queued
  and taken at once. UDP needed only the ICMPv6 rule. An unprivileged agent
  cannot forge a source to reflect an answer off `lo` (`IP_FREEBIND` still fails the route lookup;
  `IP_TRANSPARENT` needs NET_ADMIN); when root forces it, the answer leaves by eth0 and
  `denied_service` counts it.

- **A refused connection is recorded by the filter, not sampled.** With those `lo` answers accepted, a
  refused IPv4 TCP connect fails in milliseconds, so the one-second socket sample (`connecting` rows)
  stopped seeing them and `coop net blocked` had nothing to find. Each IPv4 refusal of the agent's TCP
  (the `protected4` reject and the final deny) is directly preceded by a rule with no verdict that
  adds `ip daddr . tcp dport . tcp sport` to the dynamic set `refused4` (`MaxRefusedAttempts` 128,
  `RefusedAttemptLifetime` 10 s). The add must stay a rule of its own: a full dynamic set makes the
  rule holding the add stop matching (`NFT_BREAK`), so an add inside the reject would turn a full set
  into a fall-through to the service drops, a hang counted as `denied_service`. The kernel sampler
  lists the set beside the counters (`KernelCounters.Refused`); the collector keeps one
  `direct_tcp_attempt` (source `kernel`) per new entry (`recordRefused`) and marks a full set
  `refused_attempt_capacity`. The socket sample still records IPv6 attempts. A counters reply can
  carry 512 grant counters plus a full set, so replies read up to `maxControlReplyBytes` (64 KiB);
  requests stay at 4 KiB. Checked on pinned nft 1.0.2 and the OrbStack 7.2 kernel: refusals are
  recorded, granted and redirected TLS connections are not, and a full set still refuses.

- The upstream PORT is the kernel's, never the client's. `policy.Domain(name, port)` runs in the
  guard (`Inspect`, given the original destination's port by `Guard.forward`), again in the
  controller before any element is installed (`Controller.Admit`), and leases are
  `ipv4_addr . inet_service` pairs (`ip daddr . tcp dport @leases4 accept`), so one address on two
  granted ports is two leases. A connection whose original destination IS the listener was dialed
  straight at the guard — nothing redirected it, so it declares no port — and is refused as
  `tls_direct_dial_refused` and counted (`Guard.destination`). That is spec §5's "a direct dial
  cannot select an upstream port", and it is why the guard's own egress rule is port-agnostic only
  for ESTABLISHED flows.

- **`tls_direct_dial_refused` and `dns_query_invalid` carry no destination.** The box shares the
  gateway's namespace, so anything in it can dial `127.0.0.1:15443`/`:15353` directly; the guard
  refuses the first (no redirect ⇒ no declared port) and cannot read the second as a query. A direct
  dial never declared a destination and an unreadable query never named one — which is NOT the same
  as "nothing was trying to leave": a client whose DNS is merely malformed (a missing TCP length
  prefix, an oversized datagram, a multi-question query — `Guard.dnsTCP`, `Guard.dnsUDP`,
  `parseQuery`) was trying to resolve a real name. Investigated 2026-09-19/20 (task
  `…-find-why-a-filtered-run-s-teardown-can-record-di`): a run's 4+4 burst was read as a teardown
  artifact, but the evidence timeline put it 49 s into a 78 s run, 0.6 s before a SUCCESSFUL
  connection to the same host — and a live repro (a box dialing both listeners) produced exactly
  those two reasons mid-run. So every surface now separates them from blocked traffic
  (`networkreport.LocalRefusal`, used by `net inspect`, `net watch`, the run listing, the box
  summary and the loop's iteration block) instead of folding them into "remote addresses". Since
  2026-09-20 the event also carries the client's OWN port (`GuardEvent.SourcePort` →
  `networkview.Denial.SourcePort`, rendered as "from port N inside the box", and carried to a fleet
  reader through `workerproto.NetworkDenial.SourcePort`): it is the only handle on WHICH client,
  since there is no destination to look up, and it survives a destinations-withheld projection
  because a port inside the box names no endpoint. It is a SOURCE — never fed to `Destination()`,
  never counted as traffic.

- The pinned Envoy 1.40.2 `tls_inspector` caps ClientHello at 16 KiB, so both inspection layers use
  the same bound (`MaxHelloBytes` in hello.go, `max_client_hello_size` in envoy.go's
  `EnvoyBootstrap`).
- Envoy runs with `--disable-hot-restart` (`GuardRuntime.Run` in `service.go`): the box shares the
  guard's network namespace, and Envoy's hot-restart socket is an abstract Unix socket, which
  belongs to the namespace and ignores mounts, so the private tmpfs cannot hide it from the agent.
  Its access log format is a YAML block scalar because a single-quoted `\n` is literal text and
  silently stops line intake (the access log's `inline_string` in `EnvoyBootstrap`).
- Envoy's `idle_timeout` on both `tcp_proxy` listeners counts time with no byte in either direction,
  not a dead peer. It is one hour, so quiet SSH, WebSocket and tool-call connections stay open.
- An MCP route pings its HTTP/2 connection after a quiet minute and gives it up after five more
  without an answer (`setTransport`): shorter would cut a server busy in one tool, and the agent
  would repeat a change. A secret route pings after six quiet minutes, because gRPC servers close a
  client that pings more often than every five. An HTTP/1 connection has no ping: Envoy's
  `tcp_keepalive` on the upstream cluster ends one whose path died after about six minutes. The far
  end's kernel answers it, so a busy server is not cut.
- An admitted AAAA question gets a local NOERROR/NODATA answer, never REFUSED: refusing makes a
  dual-stack musl client (the Codex image) discard its valid A answer (`Resolver.Answer`). HTTPS,
  SVCB and SRV questions get the same (`answeredEmpty`), so an approved host is not listed as denied.
  So do `_http._tcp.deb.debian.org` and, for a Compose service `db`, `_postgres._tcp.db`: those three
  types drop leading underscore labels before the name check (`admitsServiceName`). A and AAAA questions for such a name stay REFUSED.
  A refused service lookup is recorded under the host without those labels, as `unapproved_name` when
  that host is a domain, since approving it would answer the lookup. For a single label, which a
  `service:` rule would answer, it is `service_not_approved`. An A or AAAA question for one label
  records the same, except `localhost` (`namesService`).
  An admitted A question whose upstream answer is NXDOMAIN or empty passes that answer on; every
  other failure is SERVFAIL. All of them record `dns_no_address` or their own reason.
- A CNAME target may hold an underscore, as some CDN names do (`chainName` in resolver.go). The
  queried name may not, and the final addresses get the same checks.
- Expiry authority is `BootInstant`, absolute nanoseconds on CLOCK_BOOTTIME (clock.go). Never
  convert one to a `time.Time` or a context deadline — an ordinary Go timeout is a wakeup, a
  boot-clock check independently rejects a suspended or late kernel.
- nft 1.0.2 rejects a table argument after `list counters inet`, and its JSON formatter prints
  UINT64_MAX as `-1` (`readKernelCounters` and `nftUnsigned` in kernel_events.go); only that private
  parser reinterprets it.
- On OrbStack every Docker network also gets a HOST address (`192.168.<n>.0` on the Mac), so
  another filtered box's start — or another project's `compose up` — adds addresses outside a
  running box's launch envelope. The watch used to stop the run on that ("host address … appeared
  after this run's protected addresses were set"), which made two filtered runs kill each other in
  a loop: each respawn created the network that tripped the other (2026-09-12, ~60 ACP respawns in
  eight minutes). `reconcileTopology` (`box/filtered_launch.go`) now re-renders `protected4` in
  place through `protectedSetUpdate` — one atomic `flush set; add element` batch, verified on the
  pinned nftables 1.0.2 (nested prefixes auto-merge; a refused element leaves the set unchanged);
  the rendering mirrors `initialRules` and stays on the host so the embedded gateway sources (and
  therefore the qualified image) are byte-identical —
  records the grown envelope on the execution (with a context the run's end does not cancel: the
  address is already in `f.protected`, so no later tick would record it), and stops the run only
  when the update is refused
  or the 256-range cap is passed. A gone address keeps its denial; an IPv6 address is recorded but
  never rendered (the gateway drops IPv6 wholesale). The message still names the address.

`runtime.Docker.Networks` reads `/networks` through the frozen Docker socket. The list response
contains local IPAM configuration. Swarm entries get exact-ID inspections because list prefers
cluster records, which can omit subnets allocated by node-local drivers. Swarm IDs are opaque
strings, not container-style hex IDs. Every census fences its reads with daemon identity checks,
rejects incomplete responses, and retains the existing IPv4 subnet/gateway projection. It is not
cached. Launch-time and ongoing topology reconciliation keep their existing order.

Bound named-volume exposure checks likewise use fresh exact-name `/volumes/{name}` reads,
with daemon fences around the complete inventory. Only a completed 404 confirms absence;
failed or malformed reads return no partial exposure. Wire and selected metadata have separate
bounds. Bind-backed local volumes still contribute their host sources; plain-volume provenance
is not an ownership grant. Generic runtime dialects and volume mutations retain their CLI paths.
Gateway volume ownership checks use the same bounded read, verifying daemon identity
before and after it, including on a 404. Keep the exact labels, local driver, scope,
creation time and empty options checks separate from exposure checks.

**Observation** joins three unrelated sources in the collector: Envoy's per-flow access log (the
only place bytes are metered), sampled `/proc/net/tcp` rows, and nftables counters. TLS flows are
observed; raw grants are only counted, per kernel counter; refused datagrams are a number with no
destination, and co:op reports UNKNOWN rather than zero for anything unmeasured. Envoy is drained
before the guard so a proxy event's admission registration is already eligible in the same sample
(`Collector.sample`). A flow the proxy ended keeps its upstream socket in the kernel for a few
samples; since 2026-09-10 the collector retains up to 128 such closed tuples and lets one explain
exactly one lingering inode before it would be reported as a boundary gap
(`Collector.closeAccountsFor`). That was worth fixing: the gap marked a fully metered smoke receipt
partial and made `coop net setup` refuse a clean run about one time in three. A retained close
expires after `ObservationStaleAfter` (3 s, three sampling intervals) and is evicted then, so a
reused ephemeral port minutes later cannot hide a real gap; an unreadable clock folds nothing and
evicts nothing. The resolver's own DoH connection leaves the same remnant, and is explained the same
way — but only by exact identity. While a connection is owned, the first inventory row at its tuple,
claimed by nothing else, BINDS its inode. A connection dialed and released between two samples never
meets a sample, so `track()` also reads the inode from the connection's own fd (`socketInode`,
`fstat` — the number /proc/net/tcp lists) and `Close` appends (tuple, inode, boot-clock release
instant) to a bounded released list each sample drains after its inventory read (`drainReleased`).
Either way `reconcileMaintenance` retains the tuple+inode pair under the same bound and expiry as a
proxy close, `maintenanceAccountsFor` explains only that exact tuple, inode and UID 65532 within 3
s, and the bytes stay where they were metered, in the maintenance counters. What still explains
nothing: a dial the collector catches in SYN_SENT and that stays unregistered past the 3 s bound —
its only key is the peer address, and 1.1.1.1:443 is not an identity — and an inode-0 closing
remnant, which stays an ownerless `kernel_closing_remnant` (the report hides it). macOS's fstat
reports no socket inode; only the gateway's Linux container needs it.

**Cleanup** is exact-owned and ordered (`filteredExecution.cleanup` in box/filtered_cleanup.go):
remove the agent, prove the guard still answers AFTER the agent is gone, stop it, copy the single
`final.json` out of the helper-only observations volume, then the controller, then the volumes and
the artifact directory, then seal the receipt. Every exit runs the deferred containment, which
removes the containers AND attempts both named volumes once nothing can still mount them
(`containVolumes`) — an early return on lost host storage used to leak a volume pair per interrupted
run. Missing terminal evidence makes the receipt partial; it never blocks containment. When the
supervising PROCESS dies instead, nothing local can finish it: `box.RecoverNetworkRuns` is the only
path that settles such a run, and it takes every run still owed cleanup OR a receipt. A death after
the teardown removed the containers and volumes leaves at most the artifact and no receipt, and
retention keeps an unsealed run forever, so the pass finishes that one from the record alone: it
connects to the recorded daemon only for a resource still at the runtime (`recoverLeftovers`), so a
stopped or replaced daemon cannot hold the seal back, and `coop net recover` and `coop net inspect`
resolve a runtime only when cleanup is pending. There is no create/start journal (execution record
version 2): each resource has a fixed name, `coop-net-<run>-<role>`, and run labels only coop sets
(plus its supervisor's pid, start token and host, for a person reading `docker ps`). The launch asks
`AuthorizeLaunch` before each create and start, and teardown and recovery inspect each role by name
and run labels, remove what matches, and leave a holder of the name with other labels alone
(`runtime.ErrDockerOwnership`, reported as `NetworkRecovery.Unverified`). Absence proves a resource
gone only when no create of it can still be running: Docker finishes a create whose client gave up.
A create has its own minute (`runtime.DockerCreateTimeout`, which `filteredControlTimeout` names;
every other Docker CLI call keeps a 15-second bound). The final observation's archive read gets that
minute too (`dockerArchiveTimeout`, from the inspect to the daemon check after it), and a read that
outlasts it reaches the person as one sentence (`errFinalRecordSlow`: the record is incomplete, the box
has stopped, the work is kept), not Docker's `Docker archive read failed` over `context deadline
exceeded`; the receipt is sealed partial and the cleanup carries on either way. A container create Docker refused made
nothing and is not marked (`runtime.ErrDockerCreateRefused`: the client's exit status 125, or its
line relaying the daemon's error reply). A create with no known
outcome is marked unfinished (`markUnfinished`), in memory and in the record as
`Resource.UnfinishedCreate`, and teardown leaves it, and every volume it could hold, open in the
record. Recovery takes its absence as proof only `unfinishedCreateSettle` (10 minutes) after the mark
and reports it meanwhile as `NetworkRecovery.StillCreating`. Before removing a volume, recovery looks
up every container the record calls gone and removes any Docker created late
(`removeLateContainers`). Whether a supervisor is
gone is judged from its record, never from a label, with one exception: a run no record names any
more. Its helpers were out of every recovery's reach (one controller and its ipc volume stayed five
weeks), so the daily pass (`ReapRecordlessNetworkHelpers`, from `cli.reapTemp`) reads the
`coop.network.supervisor` label (`<pid>:<start token>:<host>`) of each `coop.network.run`
container and removes a run's containers by both labels, then its volumes by the run label, only
when no record names the run, none of its containers runs, and the label names this host and a
process provably gone. A label with no host, another host's, a live or unreadable supervisor, and an
unreadable state folder keep everything. `NetworkRecovery.Sealed` means THIS pass wrote the
receipt, never an earlier one. A record names its supervisor's host (`Supervisor.Host`, the
supervisor labels' host field), and the pass judges only a supervisor recorded here
(`supervisorRecordedHere`): another host's run is left alone with `Elsewhere` set, and a record with
no host is judged only by a coop outside a container, as v1 labels are. It runs from `coop net recover`, from `coop net inspect` of a run
owed either (scoped to that run), from the orphan sweep at a loop, fork or build start, and before
every other filtered host launch — `runBox` in `cli/boxsweep.go`, and a fork or session review gate
through `forkctl.Host.SettleFilteredRuns` — never before an open or offline one, because finding the
pending runs reads every retained record. `coop fork stop` settles one workspace's runs itself
(`box.RecoverWorkspaceRuns`: the runs whose `Project` is the fork's workspace and whose supervisor is
gone, plus that workspace's filesystem helper): a killed fork worker's agent box carries the fork's
labels, but its guard, controller and volumes carry only the run's, which the stop's label reap never
matches, so before 2026-11-06 a stopped fork kept them running until the next launch. A run it cannot
settle makes the stop warn and name `coop net recover`; it never fails the stop. The guard and controller carry only `coop.network.*`
labels (the agent also carries `coop=box`), so the box sweep alone never reclaimed them: a run
killed mid-teardown, followed only by direct launches, kept both containers and both volumes until
2026-09-18. `coop net setup` drives its ONE smoke through this same engine behind a host-only
`networkSmokeLaunch` permit (`runSetupSmoke` hands it to `runWithNetworkSmoke`) — the seam exists so
the preflight proves the exact path a workload gets, and it can never appear on a `RunSpec` a caller
builds.

**Ctrl-C while the box starts** reaches coop two ways, and both end with `Stopped before the box
started.` and exit 130 once cleanup has removed the run's containers and volumes
(`launchSections.ended`, which also keeps the stop from hiding a cleanup that failed). Typed before
Docker's attach client has the terminal, it is a SIGINT: `hostInterrupt` cancels the launch's
context, every step that takes the context stops, and the calls the signal killed say whatever they
say, none of it shown. Typed after (`docker start --attach` puts the terminal in raw mode as it
attaches, BEFORE the daemon starts the container), it is no signal at all but a byte for the box's
own tty, which kills its first process before it runs. Docker answers with a different line for
whichever step it had reached ("cannot start a stopped process", "container process is already
dead", a failed bind-mount), but always leaves the same record: the container `created`, never
started, exit code 130. `StartAttached` returns `runtime.ErrDockerStartInterrupted` for that record,
not for Docker's wording; a refused start (`exec: not found`) exits 127 and stays a plain failure.
The attach client also shares coop's process group on purpose, so its stderr is held until the
workload runs and dropped when the caller cancelled or the start was interrupted (`startupStderr`).
A pty with no controlling terminal can drive only the second case, which is how it was checked
against real Docker (2026-11-06).

Two stretches had no stop handling, and a signal killed coop there with its containers running. A
closed terminal is SIGHUP, which `hostInterrupt` now takes like SIGINT and SIGTERM (129 for it; a
filtered box was left running until the next launch settled it). And the first filtered launch on a
host qualifies it inside admission, before the launch has a context: `SetupNetwork` ran on
`context.Background()`, so Ctrl-C at `Checking filtered access:` killed coop with the check's
guard, controller, agent and volumes still up. The interactive launch now admits under
`box.UntilInterrupted` (`cli.admitUntilInterrupted`), which hands the signals back when admission
ends, and `qualifyNetworkHost` returns the cancellation (`setupStopped`) instead of the "host is not
ready" transcript, since a stop is no verdict on the host. Admission is the only stretch wrapped; the
steps between it and `box.Run`'s own handler start no container, so a signal there leaves only the
sign-in's empty staging folder. Open and offline launches have no handler of their own: their box is
a plain `docker run --rm`. A sign-in that stops this way, or whose provider quits
with status 130 (Claude, Grok) or 0 with no login written (Codex answers Ctrl-C that way,
`box.ErrNoNativeSignIn`), prints `Sign-in cancelled. Nothing was saved.`, exits 130 (129 for a
hangup) and removes its staging folder through `box.RemoveNativeSignInStage`, which refuses any
path but a `.sign-in-*` folder directly under the configuration folder. Claude's own code prompt
stops reading keys after Ctrl-D and then ignores Ctrl-C, with or without coop (a plain
`docker run -it --network none` of the client image does the same); Docker's client owns the raw
terminal, so only a key it handles itself (`--detach-keys`) could cancel from there.

The first case must not kill a create that is out. Every control call runs in its own process group,
so the terminal's SIGINT reaches only coop, and it was coop's cancelled context that SIGKILLed a
running `docker container create`. Docker finishes such a create anyway, so a Ctrl-C a fraction of a
second after `Starting …` (2 of 14 sub-second tries, agent create) ended `✗ context canceled /
network container creation outcome is unknown`, exit 1, with the run `cleanup pending` and its
volumes held until `unfinishedCreateSettle` or `coop net recover`. `runtime.settleCreate` now keeps a
cancellation from ending a create once its request is going out (before that the create is
`ErrDockerCreateNotAttempted`; a deadline still ends it): the client answers, the launch knows the
container by its ID or the volume by its name, `createContainer` then returns the plain
cancellation, and cleanup removes it by exact name like any other. Every `CreateContainer` and
`CreateVolume` goes through it, the filesystem helper's and controller's included. A second Ctrl-C
still takes the default action, which is the way out of a create that hangs its whole minute.
Checked live on OrbStack (2026-11-06): 54 cancels 0 to 250 ms into `CreateContainer`. With
`settleCreate` 44 answered with the container on the daemon, 10 went out before the request and
none were unknown; without it 22 were unknown, and 13 of those had the container on the daemon after
all.

The image is built from an embedded source tar plus a pinned Dockerfile, with no host compiler and
no repository build context (`Context` in `gatewayimage/image.go`). `gatewayimage.Pack` defines the
tar and `tools/gennetimage` writes it: the non-test Go files of `sourceDirs` (`cmd/coop-net`,
`internal/egress`, `internal/networkgateway`, `internal/networkview`, `internal/randid`,
`internal/safefile`, `internal/safetext`), `LICENSE`, and the gateway's OWN go.mod and go.sum, which name only
`sourceModules` (`go.yaml.in/yaml/v3`, `golang.org/x/net`, `golang.org/x/sys`) at the root's
versions. A bump that leaves those three alone leaves the tar, `Fingerprint()` and every user's
network setup alone, but most other bumps
(x/crypto, the sqlite modules) also raise x/sys and so still move it; until 2026-10-16 the whole
root go.mod/go.sum rode along and every Dependabot PR failed the freshness test. After a change to those
packages, `LICENSE`, the root `go` line or a gateway module's version, run
`go generate ./internal/gatewayimage` — the canonical test compares the embedded tar with a fresh
`Pack` and names the files that drifted. Makefile's early `gateway-sources-check` refuses stale bytes
without regenerating during qualification, so a stale tar is a red gate, and a filtered launch only
ever runs the exact image pair a [[restricted-networking]] qualification names.

Traps: the gateway go.mod drops the root `toolchain` line on purpose (the golang image sets
`GOTOOLCHAIN=local`, so its pinned Go builds the gateway), and `Pack` refuses any other directive
(replace, exclude, godebug, tool) until someone decides whether coop-net needs it. When coop-net
starts loading a package from another module, `TestEmbeddedGatewayModuleLoadsOnItsOwn`
(`go list -deps -mod=readonly` for Linux on the extracted tar) fails until that module joins
`sourceModules`. The YAML module's own go.mod says `go 1.16`, so if it ever gains a requirement the
build needs that module's `/go.mod` sum, which `Pack` cannot carry and `sourceModules` cannot name
(the root does not require it): that failure means revisiting `Pack`, not the list. The pinned
golang image must be at least the packed `go` line (`TestGatewayRecipeBuildsThePackedGoVersion`).
The generator compiles `gatewayimage`, so `source.tar` must exist: restore a deleted one from git
before regenerating.

The Dockerfile is embedded on its own, not in the tar: editing it leaves `source.tar` byte-identical
but still moves `Fingerprint()` (recipe plus tar), so every host sets up networking again. Its first
`FROM` is the one Go pin a network setup records: `GoBase()` reads that digest-pinned `golang` image
from the recipe for the setup's `go_base`, since co:op's box images no longer build with Go. Its
fifteen Ubuntu packages have exact version pins, including the base's own libc6 and libc-bin,
so a glibc fix does not wait for a rebuilt Envoy digest. APT reads their indexes from the dated Ubuntu
snapshot and checks the archive signature. Its mirror list lets the official Ubuntu archive (amd64)
or Ubuntu Ports (arm64) serve the .deb first, with the dated snapshot as fallback when a newer
jammy-updates package displaces the pin. The `type:deb` restriction keeps the live mirrors out of
index selection. APT verifies every downloaded package against the signed snapshot index. Move the
snapshot date with the versions, within Canonical's two-year retention window.

**Stop latency.** A run's teardown ends with the guard's terminal counters barrier
(`kernelEvents.after`): it needs a kernel sample STARTED after its cutoff, and the controller samples
nft once a second, so the barrier used to wait out up to that whole tick — the guard took ~0.5 s to exit
after SIGTERM on every filtered stop. The barrier now wakes the sampler (a sample starts at once, still
after the cutoff). On the host side (`box/filtered_cleanup.go`) the causal order is fixed — agent gone,
guard probed and stopped, final observation taken — and only independent steps overlap: the guard's
removal beside the controller's stop, and the two volumes; store writes stay serialized under `f.mu`.
Measured 2026-09-19: SIGINT→exit 1.87 s → ~1.03 s.

**Start latency.** A filtered launch (`box/filtered_launch.go`, `launch`) is ~110 Docker CLI calls of
~20–40 ms, with ~74 daemon-identity checks around them that are custody, not overhead: none may be
skipped (a review rejected skipping a read's check when nothing ran since the last one, because it
moves the check away from the start it guards). Each check is GET /info over the bound socket
(`runtime/docker.go` `readInfo`, ~4 ms) instead of a `docker info` process (~40 ms); the socket path
is the endpoint's literal bytes, and `validDockerEndpoint` refuses `%` and surrounding whitespace so
the CLI and the request cannot reach different sockets. Only
independent steps overlap, through `together`, which waits for EVERY step so a failing one never
strands its sibling's request mid-flight, and raises a step's panic again on the launch goroutine so
the run's deferred teardown still runs: the two volumes, and the guard's creation beside the
controller's start. Docker creates a container on `--network container:<id>` while the target merely
exists but refuses to start it ("cannot join network namespace of a non running container") until the
target runs, so the guard's start stays after the controller's. A guard still in registry state
`created` never ran, and cleanup skips its observation block: `docker cp` from a never-started
container reports the final file missing, a failure that never happened. Measured 2026-09-19 in this
repo: start p50 4.33 s → 3.90 s. The guard answers `probe` ~0.1 s after its start, but the launch
also waits for a READY snapshot, and the snapshot is the collector's last published sample: its first
comes before `markReady`, and on the 1 s tick the next came a whole `ObservationInterval` later — the
largest block of a start. `markReady` now wakes the collector (`Collector.Wake`, the kernel sampler's
pattern), so readiness is published when it happens: start p50 3.97 s → 3.00 s.

A missing new gateway image need not force a client rebuild after Docker has evicted
its build cache. Both automatic and explicit setup can reuse a previously qualified
client on the same daemon when only the gateway source changed. The client tag must
still resolve to that immutable ID. Verify its platform and all build labels by ID,
build the current gateway, and qualify the pair with the full smoke run.

Before creating the agent and again before starting it, the host executes `coop-net ready`.
Each call performs the strict readiness probe and then reads the snapshot. The host still checks
framing, identity, sequence and health at both boundaries. The running watchdog uses `watch`
and its separate liveness check.

## Changelog

- 2026-12-28 — A refused service lookup names its host in the record; it had no name.
- 2026-12-28 — A service lookup under the project's own Compose service gets the empty answer too
  (owner decision A).
- 2026-12-28 — Envoy probes a quiet upstream connection, so a dead HTTP/1 path no longer waits an hour.
- 2026-12-28 — A service lookup under an approved host (`_http._tcp.<host>`) gets the empty answer
  (owner decision A).
- 2026-12-28 — Lease requests queue in the guard; a burst of flows no longer overruns the
  controller's connection limit. Lookups past `MaxDNSInFlight` wait instead of failing. A missing
  approved name is answered NXDOMAIN, not SERVFAIL. HTTPS, SVCB and SRV questions for an approved
  name get an empty answer instead of REFUSED (owner decision A). An underscore is accepted in a
  CNAME target (owner decision A). Envoy closes a connection after one quiet hour, not 5 minutes.
- 2026-12-26 — Combined the probe and observation in one Docker exec at each startup boundary.
  Rechecked and reused the qualified client during gateway-only upgrades.

- 2026-12-26. Updated the Ubuntu snapshot to 20261225T000000Z for libc6 and libc-bin
  2.35-0ubuntu3.20. Checked the signed package lists and package hashes on arm64 and amd64
  and built the arm64 gateway.
- 2026-12-24. The local filtered HTTP/2 fixture checks each request against the secret connection’s own host and preserves subsequent approved requests.

- 2026-12-24. Check the limits on the created controller, guard and agent before each starts.
- 2026-12-15 — inspect gateway volumes through the bound Docker socket during setup and cleanup.
- 2026-12-14 — the daily pass removes recordless gateway helpers of a provably dead supervisor (task
  2026-12-14-reclaim-the-image-network-helper-and-image-recor); checked network_recover.go,
  filtered.go createRef, tempreap.go.
- 2026-12-12 — the socket inventory accounts for the agent's connection to an approved service
  (`boundary.serviceGranted`: the launch's `ServiceBinding` address on a TCP port of that rule). A
  service rule names no address, so `policy.Address` never matched it, and every filtered run with
  services raised a critical `unexpected_agent_connection` (617 suppressed alerts in emisar's run
  `b9d11589`; its unknown peers were exactly db:5432 and keycloak:8443).
- 2026-12-12 — `uses:` routes pinned to a pair network's shape: the producer at a subnet's last
  usable address and no protected /32, the consumer as the subnet's lower half.
- 2026-12-12 — `uses:` routes: the controller admits a consumer's box to a producer's fixed address
  on a private pair network, and nothing else across it (box/uses_network.go plans the networks).
- 2026-12-12 — the image pins fifteen packages: libc6 and libc-bin 2.35-0ubuntu3.19 for
  CVE-2026-136270, which Envoy 1.40.2's digest still ships at 3.15, and openssl/libssl3 move to
  1.31, because jammy-updates drops 1.30 from any snapshot that has glibc 3.19. Snapshot
  20261210T000000Z; checked both architectures' indexes and an arm64 build that upgraded exactly
  these six and installed the nine others.
- 2026-12-12 — the socket inventory accounts for a host browser's connection to a published serve
  port (`boundary.captured`: agent UID, local port in `Serve`, peer = `Ingress`), which counted as
  `unexpected_agent_connection` before (1897 suppressed alerts in run `9b0bacec`).
- 2026-12-14 — `coop-net watch` exits 1, not 3, for a readiness reply that timed out; only a
  refusal says the guard is down. The gateway image changed with it.
- 2026-12-11 — the guard waits out 3 minutes of Envoy admin timeouts instead of 3 checks; found
  from run `9b0bacec`'s record and its neighbours in the network state folder (task
  2026-12-11-start-the-project-s-dev-server-with-coop-up-serv). The gateway image changed with it.
- 2026-12-11 — the wall-clock seam returns Unix nanoseconds; the watch tests cover a 9 s awake turn,
  a wall clock set back and a reported failure before a sleep. The cause of the night's misses is
  marked as not measured.
- 2026-12-11 — a host sleep restarts the watch's Docker patience. Go's monotonic clock stops in a
  sleep on darwin and linux (checked in the Go 1.27.5 runtime source and both clock_gettime pages),
  so the moments Docker missed around a night added up and ended every filtered box after the wake
  (task 2026-12-11-keep-filtered-boxes-running-when-the-host-sleeps).
- 2026-12-03 — verified the arm64 gateway fetched signed indexes from the snapshot and matching packages from Ubuntu Ports when the snapshot package downloads returned HTTP 5xx.
- 2026-11-30 — the host's gateway watch waits out a Docker that does not answer or whose client
  fails (3 min) and keeps three strikes for `coop-net watch`'s own down status (exit 3).
- 2026-11-30 — box.ssh slice 5: the guard's SSH route, `AdmitSSH`, `guarded_ssh`, SSH reply ports and
  `ssh_denied`; proved live against github.com:22 (`TestRestrictedNetworkSSHRoute`).
- 2026-11-24 — bumped Envoy to 1.40.2 with the same 16 KiB ClientHello bound.
- 2026-11-23 — tolerate brief Envoy admin timeouts during a run and retain the guard's proxy stop reason.
- 2026-11-17 — the image pins thirteen packages (apt, libapt-pkg6.0, openssl and libssl3 added), seven
  from jammy-updates, from snapshot 20261109T000000Z, to move before 2028-11; verified against
  `gatewayimage/Dockerfile`.
- 2026-11-06 — a closed terminal (SIGHUP) stops a filtered launch like Ctrl-C, and Ctrl-C during the
  first launch's host check stops that check, both with the box's own cleanup; a cancelled
  `coop login` says `Sign-in cancelled. Nothing was saved.`, exits 130 (129) and removes its staging
  folder (task 2026-11-06-stop-coop-login-cleanly-at-every-point-a-person). Claude's own code prompt
  still cannot be cancelled from the keyboard after Ctrl-D: its screen stops reading keys, with or
  without coop.
- 2026-11-06 — a Ctrl-C while Docker's client creates a container or volume no longer kills the
  client (`runtime.settleCreate`), so the create's outcome is known, cleanup removes it by name and
  the stop is `Stopped before the box started.`, exit 130, instead of `outcome is unknown` with the
  run left `cleanup pending` (task 2026-11-06-stop-cleanly-on-a-ctrl-c-during-the-filtered-net).
- 2026-11-06 — `coop fork stop` settles the stopped fork's filtered runs (`box.RecoverWorkspaceRuns`),
  so a killed worker no longer leaves its guard, controller, volumes and filesystem helper running; the
  final observation's archive read has a minute, not 15 seconds, and a read that still times out is one
  plain sentence (task 2026-11-06-survive-a-killed-fork-worker-and-a-slow-docker-a).
- 2026-11-06 — Ctrl-C before the box starts is a stop, not a failure: one plain line, exit 130, the
  attach client's raw words held back, and a Ctrl-C only the box heard recognized from the daemon's
  record (task 2026-11-06-stop-a-box-start-cleanly-on-ctrl-c).
- 2026-11-06 — a container create Docker refused is a failed launch, not an unfinished one. The
  agent's names the settings to check, never Docker's text
  (task 2026-11-06-treat-docker-errors-and-ctrl-c-during-box-start).
- 2026-11-06 — refused agent TCP is recorded by the filter (`refused4`) instead of a socket sample,
  which stopped seeing it once refusals failed fast; counters replies get their own 64 KiB bound
  (task 2026-11-06-record-direct-and-unlisted-port-blocks-so-coop-n).
- 2026-11-05 — a slow counters call waits 3 s before the critical enforcer alert; a deadline-bound
  native document read no longer latches (task 2026-11-05-say-when-a-network-filter-alert-comes-from-host).
- 2026-11-04 — a closed `::1` port refuses at once too (TCP reset by rule, ICMPv6 error on `lo` for
  UDP); no other IPv6 is accepted.
- 2026-11-04 — a closed local port refuses at once and rejected traffic fails at once: the
  kernel's own answers are accepted on `lo` only, and the gateway image digest changed with them.
- 2026-11-03 — every reason code the gateway records reads as plain words in `coop net inspect`;
  `TestEveryRecordedReasonHasPlainText` reads the gateway source, so a new code needs a sentence.
- 2026-11-03 — creates now get a minute instead of the generic 15 seconds, and
  the record keeps an unanswered create's time, so recovery that runs while Docker is still
  finishing it keeps the resource for `unfinishedCreateSettle` instead of recording it gone.
- 2026-11-03 — a controller create cut off by the Docker client's 15-second bound finished after
  teardown recorded it gone, and recovery failed on its ipc volume every pass (run ac2e6d62).
  Teardown no longer takes an unfinished create's absence as proof, and recovery removes a late
  container before the volumes; the journal-era rule fccdcf77 had dropped is back without a journal.
- 2026-11-02 — checked startup policy capture and concurrent preparation against the helper
  constructors, main entrypoint and launch path. Recorded the activation/measurement boundary
  after rejecting a speculative warm pool; other gateway sections were not reverified.
- 2026-11-02 — moved bound named-volume exposure reads to the frozen socket; retained fresh
  mount checks, shared backing-path projection, daemon fences and unknown-outcome refusals.
- 2026-11-02 — network census uses a bounded list read plus exact Swarm inspections instead of CLI processes;
  verified topology projection, opaque Swarm IDs and node-local Swarm allocations. Other gateway sections were not reverified.
- 2026-10-20 — the watch's record of a grown envelope no longer shares the run's cancellation: a run
  ended between the kernel update and the record lost the address for good (CI, 2026-10-19;
  `TestFilteredWatchRecordsGrowthWhenTheRunEndsAtThatMoment`).
- 2026-10-18 — cleanup and recovery find each resource by its fixed name and run labels; the
  create/start journal and its ambiguous-create reconciliation are gone (task
  2026-10-15-replace-the-network-cleanup-journal-with-a-label).
- 2026-10-18 — coop-net now imports `internal/randid` (the shared random-ID helper), so it joined
  `sourceDirs`; four refactors had left `source.tar` stale until the batch gate caught it.
- 2026-10-17 — run records name the supervisor's host and recovery skips other hosts' runs (task
  2026-10-17-record-the-host-in-network-run-supervisor-record).
- 2026-10-17 — replaced every line-number citation with the function, constant or template it meant
  (`helperOptions`, `verifyContainer`, `initialRules`, `filteredProtectedAddresses`,
  `validServePorts`, `leaseRules`, `readOriginalDestination`, `Inspect`, `ProxyHeader`,
  `Controller.Admit`, `Guard.destination`, `Guard.dnsTCP`/`dnsUDP`, `parseQuery`, `Resolver.Answer`,
  `MaxHelloBytes`, `EnvoyBootstrap`, `readKernelCounters`, `nftUnsigned`, `Collector.sample`,
  `closeAccountsFor`, `filteredExecution.cleanup`, `containVolumes`, `runWithNetworkSmoke`), each
  re-verified at HEAD. The guard's domain check is now cited at `Inspect` (the TLS path that gets
  the kernel's port), not the service proxy's copy the old number had drifted onto.
- 2026-10-17 — `internal/safetext` joined `sourceDirs`: egress imports it for the characters
  provenance text may not hold (task 2026-10-17-escape-c1-bidi-invisible-and-line-separator-char).
  A package coop-net newly imports fails `TestEmbeddedGatewayModuleLoadsOnItsOwn` until it is
  listed there, and that test's message now names `sourceDirs` as well as `sourceModules`.
- 2026-10-17 — recovery also takes an unsealed run whose cleanup is complete (a supervisor killed
  between its artifact cleanup and its seal) and seals it `supervisor_lost` without contacting the
  daemon, which it now binds only for a resource still at the runtime, so a run left with only its
  artifact is finished with Docker down too. `coop net recover` runs a pass for such a run instead
  of reporting nothing to clean, and `coop net inspect` attempts one; both skip runtime detection
  when only the seal is owed. `NetworkRecovery.Sealed` now means this pass wrote the receipt, and
  recover adds `Wrote its final record.` under `already cleaned up`. Dropped the stale line
  reference to `RecoverNetworkRuns`; re-verified the paragraph against `filtered_cleanup.go`,
  `network_recover.go` and `cli/net_cmd.go`.
- 2026-10-16 — the output chain refuses the agent's 127.0.0.11 (Docker's resolver) before the
  loopback accepts; the order paragraph names `initialRules` instead of a stale line number.
- 2026-10-16 — the tar carries its own go.mod and go.sum, narrowed to coop-net's three modules, and
  `Pack` moved into gatewayimage so the source-dir list lives once instead of three times. Verified:
  a real golang.org/x/text bump keeps `gateway-sources-check` green while an x/crypto bump that pulls
  x/sys turns it red; the narrowed module builds a byte-identical linux/amd64 coop-net offline with
  `-mod=readonly`; removing any of its six go.sum lines or the x/sys requirement fails the load.
- 2026-10-16 — the network setup's Go base now comes from this recipe (`GoBase()` reads its
  build stage) instead of the box image's removed Go tools stage; verified against
  `gatewayimage/Dockerfile`, `image.go` and `verifyNetworkCandidate`.
- 2026-10-15 — the image's Ubuntu packages install from a dated snapshot. Recorded the snapshot facts
  (every architecture under `ubuntu`, no `Valid-Until`, intended two-year retention, which three pins
  come from jammy-updates) and that a Dockerfile edit moves the fingerprint while `source.tar` stays
  identical; verified against `gatewayimage/Dockerfile`, `image.go` and apt installs of all nine pins
  from the snapshot in throwaway arm64 and amd64 containers.
- 2026-10-15 — the `--disable-hot-restart` trap now cites `GuardRuntime.Run` and says why (abstract
  sockets belong to the shared network namespace); this card holds it since the retired egress
  experiment and its card are deleted. The rest of the card was not re-verified.
- 2026-10-13 — native broker denial now latches under its comparison mutex before teardown;
  first-stop metadata cannot be replaced by lifecycle cleanup. Deterministic admission test
  fails on the old source and passes after repair; real stream and blocked-log cleanup tests
  remain green. Separate from the historical Claude refusal investigation.
- 2026-10-13 — qualified helper clocks by same boot and verified zero boottime offsets
  across isolated namespaces, retaining exact local/host custody. Private protocol2 rejects
  legacy/missing proof. Regression failed before repair; gateway race, capless Linux kernel
  proof and all five real filtered setup checks passed on OrbStack/Docker29.8.2.
- 2026-10-09 — root module metadata is embedded too: v11 retry exposed a missed refresh after
  a tidy classification change. Reverified generator file selection, added the missing inputs
  above and an early nonmutating canonical freshness check; no networking logic changed.
- 2026-10-06 — identity checks are a socket request, not a CLI process (task 2026-10-05-cut-the-filtered-start-below-3-s-fewer-serial-do).
- 2026-09-25 — rechecked the owner-private launch configuration, nft rules and socket collector:
  the host now supplies the agent UID explicitly; zero and gateway UID 65532 are refused. Regenerated
  the embedded helper source after the source change (an unregenerated live smoke failed closed).
- 2026-09-20 — those two refusals now carry the client's loopback source port, through the
  collector and the projection, rendered as a source rather than a destination.
- 2026-09-20 — recorded what `tls_direct_dial_refused`/`dns_query_invalid` actually mean (a client
  talking to co:op's own listeners, not egress) and that the report no longer counts them as traffic.
- 2026-09-20 — two more route kinds: `download` (public bytes, no credential, exact request lines
  including the query) and `mcp-sse` (GET the stream's path, POST anywhere on that one host).
- 2026-09-20 — `coop-net broker`: the same broker, in a helper beside an OPEN box, with a direct
  dialer, its own config (`OpenBrokerConfig`, MCP routes only), an address printed when its listeners
  accept, and stdin EOF as its stop signal.
- 2026-09-20 — the host makes the same header judgment first (`MCPSecretHeader`), and the proxy's
  own forwarded headers are refused as secret carriers.
- 2026-09-19 — an `mcp` route may carry its secret in one header of its own (`mcpSecretHeader`),
  not only `Authorization: Bearer`.
- 2026-09-19 — the broker admits through the guard's `admitLease` (waits out a busy controller), and
  the resolver asks again after an answer that arrived already expired; both surfaced as spurious
  broker denials when a filtered session opened two MCP servers at once.
- 2026-09-19 — broker routes gained a kind (`provider`, `mcp`) and a method set; up to 72 routes;
  `Admits` lets an exact route's path end in a slash (MCP endpoints use them); a prefix route still
  refuses a slash-terminated path.
- 2026-09-19 — the credential broker serves one loopback listener per brokered route (15580+i),
  each bound to its own substitute and endpoint (`Admits`).
- 2026-09-19 — a resolver connection dialed and released between two samples no longer leaves a
  false "may be missing" warning: `track()` reads its inode from the fd and the collector retires
  its released identity like a bound one (human decision A on task
  2026-09-18-attribute-the-gateway-s-own-resolver-sockets-aft). Supersedes the 2026-09-10 note that
  such a connection stays `unattributed_socket` on purpose.
- 2026-09-19 — `markReady` wakes the collector, so the first ready snapshot no longer waits out the
  1 s observation tick (start 3.97 s → 3.00 s)
- 2026-09-19 — the filtered launch overlaps its independent steps (volumes; guard creation beside the
  controller's start) and cleanup skips the observation block of a guard that never started (start
  4.33 s → 3.90 s); re-pointed the controller/guard line references, which had drifted
- 2026-09-19 — the terminal counters barrier wakes the sampler; filtered cleanup overlaps independent
  steps (stop 1.87 s → ~1.03 s)
- 2026-09-18 — the guard's flow lifetime and admission budget are separate contexts; the private
  leg's close used to follow the 10 s admission deadline and cut every long guarded TLS flow. The
  credential broker's dial was checked: its admission context bounds only the dial.
- 2026-09-18 — every filtered host launch settles interrupted runs before its own gateway starts
  (`runBox`; fork and session gates through `forkctl.Host.SettleFilteredRuns`), since a
  mid-teardown kill left the guard, controller and both volumes to launches that never swept. Proved live by `TestKilledFilteredRunIsSettledByTheNextLaunch`
  (`networkruntimee2e`); re-verified the cleanup paragraph against `filtered_cleanup.go` and
  `network_recover.go`.
- 2026-09-13 — filtered Compose service closures now use an internal network and the existing guard's
  bounded CONNECT path for approved TLS; startup waits for gateway readiness, and direct internet
  remains blocked independently of proxy variables.
- 2026-09-12 — topology growth is reconciled in place instead of ending the run: the host's
  `protectedSetUpdate` mirrors `initialRules`' rendering (kept out of the embedded sources so the
  qualified image is unchanged); verified the flush+add batch live on the pinned gateway image and
  against `TestFiltered*Protection*`
- 2026-09-10 — the retired-maintenance sibling is closed: an owned DoH connection binds its inode
  from the first unambiguous inventory row, the release retains that exact identity like a proxy
  close, and both folds share one bounded retain helper. A connection no sample bound (an in-flight
  dial) stays `unattributed_socket` on purpose — recorded here because the peer address is the
  tempting wrong key. Re-verified the closed-flow and cleanup facts above against their sources.
- 2026-09-10 — TLS on non-standard ports: the capture set, the lease set and the PROXY header all
  carry the port; the guard reads it with SO_ORIGINAL_DST and refuses a direct dial; Envoy's
  `upstream_port_override` is gone; `visible-sni-tls-ports-v3` is the new qualification contract, so
  every host re-runs `coop net setup`. Proved live against `dns.google:853`.
- 2026-09-10 — S7c: chain order documented (agent loopback and approved services BEFORE the
  protected drop, address grants after), protected set now includes the daemon's subnets and
  gateways, served ports accept only the bridge gateway, the closed-flow fold expires, cleanup
  contains volumes on every exit, and interrupted runs are settled by `coop net recover`.
- 2026-09-10 — created from the shipped gateway, carrying forward the still-true facts (Envoy
  16 KiB ceiling and hot restart, the boot-clock domain, PROXY v2, AAAA NODATA, the nft parser)
  from the eleven deleted WIP cards; re-verified each against the sources above.
