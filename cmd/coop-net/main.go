// coop-net runs only inside the trusted gateway image. It is not an agent tool
// or a second host CLI. Every path and executable is fixed by the release.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/AndrewDryga/coop/internal/networkgateway"
)

func main() {
	if err := run(); err != nil {
		// Gateway failures are fixed reason codes; parser/process errors must
		// not leak private configuration or provider data through Docker logs.
		fmt.Fprintln(os.Stderr, err)
		if networkgateway.IsGatewayDown(err) {
			os.Exit(networkgateway.WatchDownStatus)
		}
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) == 3 && os.Args[1] == "service-relay" {
		return networkgateway.RunServiceRelay(context.Background(), os.Args[2], os.Stdin, os.Stdout)
	}
	if len(os.Args) == 3 && os.Args[1] == "ssh-agent-relay" {
		// The socket path is the release's, never a caller's choice.
		if os.Args[2] != networkgateway.SSHAgentSocketPath {
			return networkgateway.Failure("ssh_agent_socket_invalid")
		}
		return networkgateway.RunSSHAgentRelay(context.Background(), os.Args[2], os.Stdin, os.Stdout)
	}
	if len(os.Args) == 2 && os.Args[1] == "inference-relay" {
		// The same binary-safe relay, on the local inference socket: it carries bytes and reads none.
		return networkgateway.RunLocalInferenceRelay(context.Background(), os.Stdin, os.Stdout)
	}
	if len(os.Args) != 2 {
		return networkgateway.Failure("gateway_role_invalid")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	// An open run's broker helper has no gateway launch configuration, only its routes.
	switch os.Args[1] {
	case "broker":
		return networkgateway.RunOpenBroker(ctx, os.Stdin, os.Stdout)
	case "native-broker":
		return networkgateway.RunNativeBroker(ctx, os.Stdin, os.Stdout)
	}
	file, err := os.Open(networkgateway.LaunchConfigPath)
	if err != nil {
		return networkgateway.Failure("gateway_configuration_invalid")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return networkgateway.Failure("gateway_configuration_invalid")
	}
	config, err := networkgateway.ReadLaunchConfig(file)
	if err != nil {
		return err
	}
	switch os.Args[1] {
	case "controller":
		return networkgateway.RunController(ctx, config)
	case "guard":
		gateway, err := networkgateway.NewGuardRuntime(config)
		if err != nil {
			return err
		}
		return gateway.Run(ctx)
	case "probe":
		return networkgateway.ProbeRuntime(ctx, config)
	case "live":
		return networkgateway.ProbeRuntimeLiveness(ctx, config)
	case "ready":
		if err := networkgateway.ProbeRuntime(ctx, config); err != nil {
			return err
		}
		value, err := networkgateway.ObserveRuntime(ctx, config)
		if err != nil {
			return err
		}
		if json.NewEncoder(os.Stdout).Encode(value) != nil {
			return networkgateway.Failure("observation_unavailable")
		}
		return nil
	case "watch":
		// A live guard can publish degraded health while it retries a proxy timeout.
		// Observation loss does not decide the exit status of this liveness check.
		// A guard that did not answer in time exits 1, not WatchDownStatus: a loaded host holds a
		// live guard's reply back for seconds, and the host's watch gives such probes its patience.
		// A guard that is really stuck misses the controller's heartbeat, stops, and then says so.
		if err := networkgateway.ProbeRuntimeLiveness(ctx, config); err != nil {
			if networkgateway.ControlUnanswered(err) {
				return err
			}
			return networkgateway.GatewayDown(err)
		}
		if value, err := networkgateway.ObserveRuntime(ctx, config); err == nil {
			_ = json.NewEncoder(os.Stdout).Encode(value)
		}
		return nil
	default:
		return networkgateway.Failure("gateway_role_invalid")
	}
}
