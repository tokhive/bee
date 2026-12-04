// Command workspace-bridge runs inside a harness sandbox on the Provider's
// machine. It gives the official agent harness a loopback model endpoint and
// forwards that endpoint to the per-session unix socket the Bee serves. The
// sandbox has no network; this is the only path its model traffic takes.
//
// It is not a proxy for a buyer's arbitrary traffic: the Bee accepts only the
// inference paths the official harnesses use and carries each request to Hive
// over the Provider's authenticated tunnel.
package main

import (
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
)

// placeholderKey is what the harness presents as its API key. Hive identifies
// the workspace from the tunnel stream, not from a key, so no credential ever
// enters the sandbox.
const placeholderKey = "tokhive-workspace"

func main() {
	socket := flag.String("socket", "/run/tokhive/inference.sock", "provider inference socket")
	listen := flag.String("listen", "127.0.0.1:18080", "loopback endpoint for the harness")
	harness := flag.String("harness", "", "harness to run: codex or claude")
	flag.Parse()

	if *harness != "codex" && *harness != "claude" {
		fatalf("unsupported harness %q", *harness)
	}
	if err := checkLoopback(*listen); err != nil {
		fatalf("%v", err)
	}
	// The Bee always supplies the harness and its flags after "--": one place
	// decides what a harness runs with, so the two cannot drift apart.
	args := flag.Args()
	if len(args) == 0 {
		fatalf("no harness command: the caller passes the harness after --")
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		fatalf("listen on %s: %v", *listen, err)
	}
	defer listener.Close()
	go serve(listener, *socket)

	command := exec.Command(args[0], args[1:]...)
	command.Env = append(os.Environ(), harnessEnv(*harness, *listen)...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			os.Exit(exit.ExitCode())
		}
		fatalf("run %s: %v", args[0], err)
	}
}

// serve accepts the harness's loopback connections and joins each to the
// provider socket. The harness reuses a connection across requests, so the
// relay stays open until either side closes it.
func serve(listener net.Listener, socket string) {
	for {
		client, err := listener.Accept()
		if err != nil {
			return
		}
		go relay(client, socket)
	}
}

func relay(client net.Conn, socket string) {
	defer client.Close()
	upstream, err := net.Dial("unix", socket)
	if err != nil {
		return
	}
	defer upstream.Close()
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, client)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		done <- struct{}{}
	}()
	<-done
}

// harnessEnv points the official client at the loopback endpoint. The
// placeholder key satisfies the client's own auth check; Hive authorizes the
// request by the workspace the tunnel stream belongs to.
func harnessEnv(harness, listen string) []string {
	base := "http://" + listen
	env := []string{
		"NO_PROXY=127.0.0.1,localhost,::1",
		"no_proxy=127.0.0.1,localhost,::1",
		"HTTP_PROXY=",
		"HTTPS_PROXY=",
	}
	switch harness {
	case "codex":
		env = append(env,
			"HIVE_API_KEY="+placeholderKey,
			"OPENAI_API_KEY="+placeholderKey,
			"OPENAI_BASE_URL="+base+"/v1",
		)
	case "claude":
		env = append(env,
			"ANTHROPIC_API_KEY="+placeholderKey,
			"ANTHROPIC_BASE_URL="+base+"/anthropic",
			"CLAUDE_CONFIG_DIR=/workspace/.claude",
		)
	}
	return env
}

func checkLoopback(address string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("listen must be host:port: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("listen must be a loopback IP address, not %q", host)
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return fmt.Errorf("listen has an invalid port %q", port)
	}
	return nil
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "workspace-bridge: "+format+"\n", args...)
	os.Exit(125)
}
