// Package config loads and validates entropy.yaml, the file that registers
// the environment's services and dependencies.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Kinds are the dependency types Entropy knows how to check.
var Kinds = []string{"redis", "mongodb", "postgres", "rabbitmq", "http", "https"}

// BuiltinHost is where the built-in Toxiproxy's proxies listen by default,
// and what auto in a dependency address means without a toxiproxy.api:
// loopback, so nothing is exposed on the network.
const BuiltinHost = "127.0.0.1"

// AutoHost as the host of toxiproxy.api or of a dependency address stands for
// the container host, which Entropy detects on every sync, e.g. http://auto:8474.
const AutoHost = "auto"

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

type Config struct {
	Environment  Environment  `yaml:"environment" json:"environment"`
	Toxiproxy    Toxiproxy    `yaml:"toxiproxy" json:"toxiproxy"`
	Dependencies []Dependency `yaml:"dependencies" json:"dependencies"`
	Services     []Service    `yaml:"services" json:"services"`
	Experiments  []Experiment `yaml:"experiments" json:"experiments"`
}

type Environment struct {
	Name string `yaml:"name" json:"name"`
}

type Toxiproxy struct {
	// API is an external Toxiproxy, e.g. one in a container. Empty means the
	// one built into Entropy.
	API string `yaml:"api" json:"api"`
}

type Dependency struct {
	Name string `yaml:"name" json:"name"`
	Kind string `yaml:"kind" json:"kind"`
	// Address is where services, and Entropy's checks, reach the dependency
	// through the proxy, e.g. localhost:6379.
	Address string `yaml:"address" json:"address"`
	// Upstream is the real dependency as Toxiproxy sees it, e.g. redis:6379.
	// With the built-in Toxiproxy, auto:<port> means the container host,
	// for a dependency in a container with a published port.
	Upstream string `yaml:"upstream" json:"upstream"`
	// Listen is the proxy's listen address inside Toxiproxy. Defaults to the
	// port from Address on 127.0.0.1 with the built-in Toxiproxy, and on
	// 0.0.0.0 with an external one (inside its container).
	Listen string `yaml:"listen" json:"listen"`
	// Redirect (https only) means the hostname is pointed at Toxiproxy through
	// the hosts file, so the check also verifies it resolves to loopback.
	Redirect bool `yaml:"redirect" json:"redirect"`
}

type Service struct {
	Name        string `yaml:"name" json:"name"`
	BaseURL     string `yaml:"baseUrl" json:"baseUrl"`
	HealthCheck string `yaml:"healthCheck" json:"healthCheck"`
	// HealthCommand names one of Commands to use as the health check instead:
	// exit code 0 means Reachable.
	HealthCommand string `yaml:"healthCommand" json:"healthCommand"`
	// HealthEverySec re-runs HealthCommand in the background. 0, the default,
	// runs it only on Sync, on "Check now" and before experiments, because a
	// command can be slow and have side effects (e.g. issuing tokens).
	HealthEverySec int       `yaml:"healthEverySec" json:"healthEverySec"`
	Uses           []string  `yaml:"uses" json:"uses"`
	Commands       []Command `yaml:"commands" json:"commands"`
}

// Command is a command line that exercises the service, e.g. a `bru run`.
// Exit code 0 means the request behaved as expected.
type Command struct {
	Name string `yaml:"name" json:"name"`
	// Run is the command line as you'd type it: cmd.exe runs it on Windows, sh elsewhere.
	Run string `yaml:"run" json:"run"`
	// Cwd is the working directory. Relative paths are resolved against the
	// config file's folder, which is also the default.
	Cwd        string `yaml:"cwd" json:"cwd"`
	TimeoutSec int    `yaml:"timeoutSec" json:"timeoutSec"`
}

const (
	DefaultCommandTimeoutSec = 30
	MaxCommandTimeoutSec     = 600
	MinHealthEverySec        = 15
	MaxHealthEverySec        = 86400
)

// Load reads, defaults and validates the config file at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parse(data, path)
}

// yamlHints say how to fix YAML errors whose own message doesn't.
var yamlHints = []struct{ match, hint string }{
	{"mapping values are not allowed", `a value on that line contains ": "; put the value in quotes, e.g. description: "Expected: a clean 500"`},
	{"did not find expected key", "check the indentation of that line against the lines above it"},
	{"found character that cannot start any token", "a tab, or a character like @ or ` at the start of a value: indent with spaces, quote the value"},
}

// withHint adds a hint on how to fix err, if one is known.
func withHint(err error) error {
	for _, h := range yamlHints {
		if strings.Contains(err.Error(), h.match) {
			return fmt.Errorf("%w (hint: %s)", err, h.hint)
		}
	}
	return err
}

// decode reads the file's content as written, without defaults or validation.
func decode(data []byte, path string) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: file is empty", path)
		}
		err = withHint(explainYAML(err, configSections))
		if strings.HasPrefix(err.Error(), "\n") {
			return nil, fmt.Errorf("%s:%w", path, err)
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

// parse is Load for content that may not be on disk yet; path is where it lives.
func parse(data []byte, path string) (*Config, error) {
	cfg, err := decode(data, path)
	if err != nil {
		return nil, err
	}
	cfg.applyDefaults(filepath.Dir(path))
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%s:\n%w", path, err)
	}
	return cfg, nil
}

// applyDefaults fills in optional fields; dir is the config file's folder.
func (c *Config) applyDefaults(dir string) {
	if c.Environment.Name == "" {
		c.Environment.Name = "local"
	}
	listenHost := "0.0.0.0"
	if c.Builtin() {
		listenHost = BuiltinHost
	}
	for i := range c.Dependencies {
		d := &c.Dependencies[i]
		if d.Listen == "" {
			if _, port, err := net.SplitHostPort(d.Address); err == nil {
				d.Listen = net.JoinHostPort(listenHost, port)
			}
		}
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	for i := range c.Services {
		for j := range c.Services[i].Commands {
			cmd := &c.Services[i].Commands[j]
			if cmd.TimeoutSec == 0 {
				cmd.TimeoutSec = DefaultCommandTimeoutSec
			}
			switch {
			case cmd.Cwd == "":
				cmd.Cwd = dir
			case !filepath.IsAbs(cmd.Cwd):
				cmd.Cwd = filepath.Join(dir, cmd.Cwd)
			}
			cmd.Cwd = filepath.Clean(cmd.Cwd)
		}
	}
	for i := range c.Experiments {
		c.Experiments[i].applyDefaults()
	}
}

// Validate reports every problem in the config, not just the first one.
func (c *Config) Validate() error {
	v := &validator{}
	if c.Toxiproxy.API != "" {
		if u, err := url.Parse(c.Toxiproxy.API); err != nil || u.Scheme == "" || u.Host == "" {
			v.bad("toxiproxy.api: %q is not a URL", c.Toxiproxy.API)
		}
	}
	deps := map[string]bool{}
	for i, d := range c.Dependencies {
		v.dependency(fmt.Sprintf("dependencies[%d]", i), d, deps, c.Builtin())
	}
	services := map[string]bool{}
	byName := map[string]Service{}
	for i, s := range c.Services {
		v.service(fmt.Sprintf("services[%d]", i), s, services, deps)
		byName[s.Name] = s
	}
	experiments := map[string]bool{}
	for i, e := range c.Experiments {
		v.experiment(fmt.Sprintf("experiments[%d]", i), e, experiments, deps, byName)
	}
	return errors.Join(v.errs...)
}

type validator struct{ errs []error }

func (v *validator) bad(format string, args ...any) {
	v.errs = append(v.errs, fmt.Errorf(format, args...))
}

// name checks a name and returns the label for later messages: the name
// itself, or its position when the name is missing.
func (v *validator) name(what, position, name string, seen map[string]bool) string {
	switch {
	case name == "":
		v.bad("%s: name is required", position)
		return position
	case !namePattern.MatchString(name):
		v.bad("%s %q: name may only contain letters, digits, '.', '_' and '-'", what, name)
	case seen[name]:
		v.bad("%s %q is declared twice", what, name)
	}
	seen[name] = true
	return name
}

// dependency checks d; builtin is whether the config uses the built-in Toxiproxy.
func (v *validator) dependency(position string, d Dependency, seen map[string]bool, builtin bool) {
	label := v.name("dependency", position, d.Name, seen)
	if !slices.Contains(Kinds, d.Kind) {
		v.bad("%s: kind %q is not one of %s", label, d.Kind, strings.Join(Kinds, ", "))
	}
	if !isHostPort(d.Address) {
		v.bad("%s: address %q must be host:port", label, d.Address)
	}
	if !isHostPort(d.Upstream) {
		v.bad("%s: upstream %q must be host:port", label, d.Upstream)
	}
	if hostOf(d.Upstream) == AutoHost && !builtin {
		v.bad("%s: upstream can use %s only with the built-in Toxiproxy (no toxiproxy.api); "+
			"an external Toxiproxy reaches the upstream from its own network, e.g. redis:6379", label, AutoHost)
	}
	// An empty listen only means the default couldn't be derived from a bad address, already reported.
	if d.Listen != "" && !isHostPort(d.Listen) {
		v.bad("%s: listen %q must be host:port", label, d.Listen)
	}
	if d.Redirect && d.Kind != "https" {
		v.bad("%s: redirect only applies to kind https", label)
	}
	if d.Redirect && hostOf(d.Address) == AutoHost {
		v.bad("%s: redirect needs the hostname in address, not %s", label, AutoHost)
	}
}

func (v *validator) service(position string, s Service, seen, deps map[string]bool) {
	label := v.name("service", position, s.Name, seen)
	if u, err := url.Parse(s.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		v.bad("%s: baseUrl %q must be an http(s) URL", label, s.BaseURL)
	}
	if s.HealthCheck != "" && !strings.HasPrefix(s.HealthCheck, "/") {
		v.bad("%s: healthCheck %q must be a path starting with /", label, s.HealthCheck)
	}
	for _, dep := range s.Uses {
		if !deps[dep] {
			v.bad("%s uses %q: no such dependency", label, dep)
		}
	}
	commands := map[string]bool{}
	for j, cmd := range s.Commands {
		v.command(label, fmt.Sprintf("%s/commands[%d]", label, j), cmd, commands)
	}
	v.health(label, s, commands)
}

func (v *validator) health(label string, s Service, commands map[string]bool) {
	if s.HealthCommand != "" {
		if s.HealthCheck != "" {
			v.bad("%s: use either healthCheck or healthCommand, not both", label)
		}
		if !commands[s.HealthCommand] {
			v.bad("%s: healthCommand %q is not one of its commands", label, s.HealthCommand)
		}
	}
	switch {
	case s.HealthEverySec == 0:
	case s.HealthCommand == "":
		v.bad("%s: healthEverySec only applies with healthCommand", label)
	case s.HealthEverySec < MinHealthEverySec || s.HealthEverySec > MaxHealthEverySec:
		v.bad("%s: healthEverySec must be 0 (on demand) or between %d and %d", label, MinHealthEverySec, MaxHealthEverySec)
	}
}

func (v *validator) command(service, position string, cmd Command, seen map[string]bool) {
	label := v.name(service+" command", position, cmd.Name, seen)
	if label != position {
		label = service + "/" + label
	}
	if strings.TrimSpace(cmd.Run) == "" {
		v.bad("%s: run is required", label)
	}
	if cmd.TimeoutSec < 1 || cmd.TimeoutSec > MaxCommandTimeoutSec {
		v.bad("%s: timeoutSec must be between 1 and %d", label, MaxCommandTimeoutSec)
	}
	if info, err := os.Stat(cmd.Cwd); err != nil || !info.IsDir() {
		v.bad("%s: cwd %q is not a folder", label, cmd.Cwd)
	}
}

func isHostPort(s string) bool {
	_, port, err := net.SplitHostPort(s)
	return err == nil && port != ""
}

func hostOf(hostport string) string {
	host, _, _ := net.SplitHostPort(hostport)
	return host
}

// Builtin reports whether the config uses the Toxiproxy built into Entropy,
// which it does unless toxiproxy.api names another one.
func (c *Config) Builtin() bool { return c.Toxiproxy.API == "" }

// AutoAPIPort returns the port of toxiproxy.api when its host is AutoHost,
// and ok false when the API has an explicit host.
func (c *Config) AutoAPIPort() (port string, ok bool) {
	u, err := url.Parse(c.Toxiproxy.API)
	if err != nil || u.Hostname() != AutoHost {
		return "", false
	}
	if port = u.Port(); port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return port, true
}

// SetContainerHost replaces AutoHost in toxiproxy.api and in dependency
// addresses with host. Without an auto API, dependencies' auto means the
// API's own host.
func (c *Config) SetContainerHost(host string) {
	if port, ok := c.AutoAPIPort(); ok {
		u, _ := url.Parse(c.Toxiproxy.API)
		u.Host = net.JoinHostPort(host, port)
		c.Toxiproxy.API = u.String()
	}
	for i := range c.Dependencies {
		d := &c.Dependencies[i]
		if h, port, err := net.SplitHostPort(d.Address); err == nil && h == AutoHost {
			d.Address = net.JoinHostPort(host, port)
		}
	}
}

// AutoUpstreamPorts returns the ports of upstreams whose host is AutoHost
// (built-in Toxiproxy only): containers whose published ports Entropy must
// find, e.g. on the Podman VM's address.
func (c *Config) AutoUpstreamPorts() []string {
	var ports []string
	for _, d := range c.Dependencies {
		if h, port, err := net.SplitHostPort(d.Upstream); err == nil && h == AutoHost && !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	return ports
}

// SetUpstreamHost replaces AutoHost in upstreams with host.
func (c *Config) SetUpstreamHost(host string) {
	for i := range c.Dependencies {
		d := &c.Dependencies[i]
		if h, port, err := net.SplitHostPort(d.Upstream); err == nil && h == AutoHost {
			d.Upstream = net.JoinHostPort(host, port)
		}
	}
}

// APIHost is the host of toxiproxy.api.
func (c *Config) APIHost() string {
	u, err := url.Parse(c.Toxiproxy.API)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
