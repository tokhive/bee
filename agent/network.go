package bee

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// The desktop app keeps its own network setting beside the device
// configuration. The egress configuration cannot hold it: that file is
// removed when its last account goes, and cannot be read with no target.

type networkFile struct {
	ConnectProxy string `json:"connect_proxy,omitempty"`
	// HiveDirect keeps Bee's connections to Hive off the proxy. It is
	// stored this way round so that a file without it sends Hive through
	// the proxy too, which is the default.
	HiveDirect bool `json:"hive_direct,omitempty"`
}

// hiveViaProxy is whether Bee's connections to Hive go through the proxy.
func (n networkFile) hiveViaProxy() bool { return n.ConnectProxy != "" && !n.HiveDirect }

func networkPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "network.json")
}

// readDesktopNetwork is the setting the desktop app saved; its zero value
// when there is none.
func readDesktopNetwork(configPath string) (networkFile, error) {
	file, err := openRegularNoFollow(networkPath(configPath))
	if errors.Is(err, os.ErrNotExist) {
		return networkFile{}, nil
	}
	if err != nil {
		return networkFile{}, err
	}
	defer file.Close()
	if err := validatePrivateFile(file); err != nil {
		return networkFile{}, err
	}
	var stored networkFile
	if err := json.NewDecoder(io.LimitReader(file, 4096)).Decode(&stored); err != nil {
		return networkFile{}, err
	}
	if stored.ConnectProxy != "" {
		if _, err := localConnectProxy(stored.ConnectProxy); err != nil {
			return networkFile{}, errors.New("network.json holds a connect_proxy that is not a local HTTP proxy")
		}
	}
	return stored, nil
}

func writeDesktopNetwork(configPath string, network networkFile) error {
	if network.ConnectProxy == "" {
		if err := os.Remove(networkPath(configPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	raw, err := json.MarshalIndent(network, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFile(networkPath(configPath), append(raw, '\n'), ".network-*")
}

// useDesktopProxy gives a desktop Bee the proxy the app saved, unless the
// egress configuration names one of its own, which then wins. Whether Hive
// goes through it too is left in hiveProxy for the caller to apply.
func (cfg *egressConfig) useDesktopProxy(configPath string) error {
	if cfg.ConnectProxy != "" {
		return nil
	}
	saved, err := readDesktopNetwork(configPath)
	if err != nil || saved.ConnectProxy == "" {
		return err
	}
	cfg.ConnectProxy, cfg.desktopProxy, cfg.hiveProxy = saved.ConnectProxy, true, saved.hiveViaProxy()
	return cfg.applyProxy()
}

// Proxy settings as the control interface reports them.
const (
	proxySourceNone    = ""
	proxySourceDesktop = "desktop"
	proxySourceEgress  = "egress"
)

type controlNetwork struct {
	// ConnectProxy is what Bee uses after its next start.
	ConnectProxy string `json:"connect_proxy"`
	// ActiveProxy is what this Bee uses now.
	ActiveProxy string `json:"active_proxy"`
	// Source is where ConnectProxy is kept: "desktop" (changeable here),
	// "egress" (the egress configuration, changed with bee setup) or "".
	Source string `json:"source"`
	// HiveViaProxy is whether Bee's connections to Hive also go through
	// ConnectProxy after its next start.
	HiveViaProxy    bool `json:"hive_via_proxy"`
	Editable        bool `json:"editable"`
	EnvOverride     bool `json:"env_override"`
	RestartRequired bool `json:"restart_required"`
}

func (c *controlServer) network() (controlNetwork, error) {
	active := c.egress.ConnectProxy
	out := controlNetwork{ActiveProxy: active, EnvOverride: httpproxy.FromEnvironment().HTTPSProxy != ""}
	if active != "" && !c.egress.desktopProxy {
		out.ConnectProxy, out.Source = active, proxySourceEgress
		return out, nil
	}
	out.Editable = c.manager != nil
	if c.manager == nil {
		out.ConnectProxy = active
		return out, nil
	}
	saved, err := readDesktopNetwork(c.configPath)
	if err != nil {
		return out, err
	}
	out.ConnectProxy, out.HiveViaProxy = saved.ConnectProxy, !saved.HiveDirect
	if saved.ConnectProxy != "" {
		out.Source = proxySourceDesktop
	}
	out.RestartRequired = saved.ConnectProxy != active || saved.hiveViaProxy() != c.egress.hiveProxy
	return out, nil
}

// setNetwork saves proxy and, when hiveViaProxy is given, whether Hive goes
// through it; without it the saved choice is kept.
func (c *controlServer) setNetwork(proxy string, hiveViaProxy *bool) (controlNetwork, error) {
	current, err := c.network()
	if err != nil {
		return controlNetwork{}, err
	}
	if c.manager == nil {
		return controlNetwork{}, refuse(http.StatusConflict, "network_unavailable", "this Bee was started from the command line; set connect_proxy with bee setup")
	}
	if current.Source == proxySourceEgress {
		return controlNetwork{}, refuse(http.StatusConflict, "proxy_in_egress", "the proxy is set in the egress configuration; change it with bee setup")
	}
	if proxy != "" {
		if _, err := localConnectProxy(proxy); err != nil {
			return controlNetwork{}, refuse(http.StatusBadRequest, "invalid_proxy", "the proxy must be an unauthenticated HTTP proxy at a loopback IP address and port, for example http://127.0.0.1:7890")
		}
	}
	next := networkFile{ConnectProxy: proxy, HiveDirect: !current.HiveViaProxy}
	if hiveViaProxy != nil {
		next.HiveDirect = !*hiveViaProxy
	}
	if err := writeDesktopNetwork(c.configPath, next); err != nil {
		return controlNetwork{}, err
	}
	return c.network()
}

type controlNetworkCheck struct {
	OK      bool            `json:"ok"`
	Target  string          `json:"target"`
	Problem *controlProblem `json:"problem,omitempty"`
	// Hive is the check of the way to Hive through the proxy, when it was
	// asked for and could be made.
	Hive *controlHiveCheck `json:"hive,omitempty"`
}

type controlHiveCheck struct {
	OK      bool            `json:"ok"`
	Target  string          `json:"target"`
	Problem *controlProblem `json:"problem,omitempty"`
}

// checkNetwork opens one tunnel to an official host through proxy ("" is
// direct), the way Bee opens them for an account, and closes it. With
// hiveViaProxy it then opens one to Hive through the same proxy.
func (c *controlServer) checkNetwork(ctx context.Context, proxy string, hiveViaProxy bool) (controlNetworkCheck, error) {
	if proxy != "" {
		if _, err := localConnectProxy(proxy); err != nil {
			return controlNetworkCheck{}, refuse(http.StatusBadRequest, "invalid_proxy", "the proxy must be an unauthenticated HTTP proxy at a loopback IP address and port, for example http://127.0.0.1:7890")
		}
	}
	target := "chatgpt.com:443"
	if len(c.egress.Targets) > 0 {
		target = c.egress.Targets[0]
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	result := controlNetworkCheck{Target: target}
	conn, err := (&egressConfig{ConnectProxy: proxy}).dialEgress(ctx, target)
	if err == nil {
		conn.Close()
		result.OK = true
	} else {
		code, message := "target_unreachable", "Bee could not reach the official service directly"
		if proxy != "" {
			code, message = "proxy_refused", "the proxy answered, but would not open a connection to the official service"
			if isProxyUnreachable(err) {
				code, message = "proxy_unreachable", "nothing answers at the proxy's address"
			}
		}
		result.Problem = &controlProblem{Code: code, Message: message}
	}
	// Nothing more can be learnt about Hive from a proxy that is not there.
	if proxy == "" || !hiveViaProxy || (result.Problem != nil && result.Problem.Code == "proxy_unreachable") {
		return result, nil
	}
	state, _ := c.status.device()
	hive, ok := proxiedHiveAddress(state.Hive)
	if !ok {
		return result, nil
	}
	result.Hive = &controlHiveCheck{Target: hive}
	conn, err = (&egressConfig{ConnectProxy: proxy}).dialEgress(ctx, hive)
	if err == nil {
		conn.Close()
		result.Hive.OK = true
	} else if isProxyUnreachable(err) {
		result.Hive.Problem = &controlProblem{Code: "proxy_unreachable", Message: "nothing answers at the proxy's address"}
	} else {
		result.Hive.Problem = &controlProblem{Code: "hive_refused", Message: "the proxy would not open a connection to Hive"}
	}
	return result, nil
}

func isProxyUnreachable(err error) bool {
	return strings.HasPrefix(err.Error(), "failed to connect to local egress proxy")
}

// proxiedHiveAddress is the host:port Bee reaches Hive at through a proxy, or
// false when Bee would not use the proxy for it: no Hive yet, or Hive on this
// machine.
func proxiedHiveAddress(origin string) (string, bool) {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
		return "", false
	}
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	return net.JoinHostPort(host, port), true
}
