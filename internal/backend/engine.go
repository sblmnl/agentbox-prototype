package backend

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
)

// Both backends drive a container engine CLI (docker or podman): the
// container backend directly, the vm backend with the engine's OCI VM
// runtime. The command surface used here is identical across the
// two engines, so the plumbing is shared.

// engineRun executes one engine command, folding stderr into the error.
func engineRun(bin string, runner func(args ...string) *exec.Cmd, args ...string) error {
	cmd := runner(args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w\n%s", bin, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func engineOutput(runner func(args ...string) *exec.Cmd, args ...string) (string, error) {
	cmd := runner(args...)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// engineExec runs `exec` in a started guest, forwarding signals and
// returning the in-guest exit code verbatim.
func engineExec(runner func(args ...string) *exec.Cmd, name string, es ExecSpec) (int, error) {
	args := []string{"exec", "-i"}
	if es.TTY {
		args = append(args, "-t")
	}
	if es.Root {
		args = append(args, "--user", "0:0")
	}
	if es.Workdir != "" {
		args = append(args, "--workdir", es.Workdir)
	}
	for k, v := range es.Env {
		args = append(args, "-e", k+"="+v)
	}
	args = append(args, name)
	args = append(args, es.Argv...)

	cmd := runner(args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	sigc := make(chan os.Signal, 16)
	signal.Notify(sigc, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGWINCH)
	defer signal.Stop(sigc)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigc:
				if cmd.Process != nil {
					_ = cmd.Process.Signal(sig)
				}
			case <-done:
				return
			}
		}
	}()
	err := cmd.Wait()
	close(done)
	if err == nil {
		return 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), nil
	}
	return 0, err
}

// engineExecQuiet runs a command in a started guest and reports only its exit
// code, discarding its output. Probes use it: their diagnostics belong in the
// warning agentbox composes, not interleaved raw into the user's terminal
// ("bash: connect: Network is unreachable" beside a box that came up fine
// reads as a failure when it is one retry of a healthy start-up).
func engineExecQuiet(runner func(args ...string) *exec.Cmd, name string, argv []string) (int, error) {
	args := append([]string{"exec", name}, argv...)
	cmd := runner(args...)
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), nil
		}
		return 0, err
	}
	return 0, nil
}

// engineInspect reads a guest's runtime state.
func engineInspect(runner func(args ...string) *exec.Cmd, bin, name string) (State, error) {
	out, err := engineOutput(runner, "inspect", "--format", "{{.State.Running}} {{.State.Pid}} {{.State.Status}} {{.State.ExitCode}}", name)
	if err != nil {
		return State{}, fmt.Errorf("box %q does not exist in the %s runtime", name, bin)
	}
	parts := strings.Fields(out)
	st := State{}
	if len(parts) > 0 {
		st.Running = parts[0] == "true"
	}
	if len(parts) > 1 {
		st.Pid, _ = strconv.Atoi(parts[1])
	}
	if len(parts) > 2 {
		st.Status = parts[2]
	}
	if len(parts) > 3 {
		st.ExitCode, _ = strconv.Atoi(parts[3])
	}
	return st, nil
}

// engineBuild runs an image build with progress on stderr; stdout stays
// clean. Building never involves the VM runtime: the image is the
// same artifact under both tiers.
func engineBuild(runner func(args ...string) *exec.Cmd, dir, tag string, buildArgs map[string]string, noCache bool) error {
	args := []string{"build", "-t", tag}
	if noCache {
		args = append(args, "--no-cache")
	}
	for k, v := range buildArgs {
		args = append(args, "--build-arg", k+"="+v)
	}
	args = append(args, dir)
	cmd := runner(args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// isolatedGatewayOpt asks the engine for a bridge with no host address on it.
//
// It closes a hole that `--internal` alone does not. An internal bridge has no
// route off itself, which is what makes a proxy-mode box fail closed -- but the
// bridge still carries the *host's* own address on the same segment, and every
// service the host has bound to 0.0.0.0 answers there. A dev server, a local
// model runner, a resolver, an unauthenticated engine socket: each is a path
// out of a box whose egress the proxy is supposed to be the only route for, and
// none of them appear in its audit log. This was measured, not assumed: a plain
// HTTP server on the host answered a request from inside a proxy-mode box.
//
// Docker 28 added gateway_mode_ipv4, whose "isolated" value creates the bridge
// with no host address at all. Container-to-container traffic and the engine's
// embedded DNS still work, so the sidecar topology is unaffected.
const isolatedGatewayOpt = "com.docker.network.bridge.gateway_mode_ipv4=isolated"

// createIsolatedBridge creates the box bridge, preferring one the host is not
// on. It reports whether that succeeded.
//
// Engines that do not know the option (Docker < 28, Podman) reject the create,
// so the fallback is a second attempt without it -- and the caller records the
// difference and warns on every invocation. Failing outright would make
// agentbox unusable on engines it otherwise supports; falling back quietly
// would leave a box claiming default-deny egress with the host reachable
// behind the proxy's back.
func createIsolatedBridge(run func(args ...string) error, args []string, name string, wantIsolated bool) (isolated bool, err error) {
	if wantIsolated {
		withOpt := append(append([]string{}, args...), "--opt", isolatedGatewayOpt, name)
		if err := run(withOpt...); err == nil {
			return true, nil
		}
	}
	return false, run(append(append([]string{}, args...), name)...)
}
