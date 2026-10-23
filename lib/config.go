/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/golang/glog"
	"github.com/meta/dhcplb/lib/lpm"
)

// ConfigProvider is an interface which provides methods to fetch the
// HostSourcer, parse extra configuration, provide additional load balancing
// implementations and how to handle dhcp requests in server mode
type ConfigProvider interface {
	NewHostSourcer(
		sourcerType, args string, version int) (DHCPServerSourcer, error)
	ParseExtras(extras json.RawMessage) (interface{}, error)
	NewDHCPBalancingAlgorithm(version int) (DHCPBalancingAlgorithm, error)
	NewHandler(extras interface{}, version int) (Handler, error)
}

// Config represents the server configuration.
type Config struct {
	Version int
	// Addrs is every address the relay listens on. Empty is legal: the relay
	// then serves no DHCP (see ListenAndServe).
	Addrs                []*net.UDPAddr
	Algorithm            DHCPBalancingAlgorithm
	ServerUpdateInterval time.Duration
	PacketBufSize        int
	Handler              Handler
	HostSourcer          DHCPServerSourcer
	RCRatio              uint32
	Overrides            map[string]Override
	SubnetOverrides      SubnetOverrideSource
	// Selection counts how packets reached a backend. Nil disables counting, so
	// a Config built without a registry works unchanged.
	Selection *SelectionMetrics
	// Backends is the process's one view of backend health. Like Selection it
	// is re-attached to every reloaded Config, so a reload's fresh algorithm
	// sees the same state. Nil reads every backend up.
	Backends  *BackendState
	Extras    interface{}
	CacheSize int
	CacheRate int
	Rate      int
	ReplyAddr *net.UDPAddr
}

// Override represents the dhcp server or the group of dhcp servers (tier) we
// want to send packets to.
type Override struct {
	// note that Host override takes precedence over Tier
	Host       string `json:"host"`
	Tier       string `json:"tier"`
	Expiration string `json:"expiration"`
}

// SubnetOverrideSource is the read side of the subnet override table, as used by
// the request path. It exists so overrides can come from somewhere other than a
// static file — an lpm.Trie built at load time satisfies it directly, while a
// dynamically synced source can hand back a holder that swaps the underlying
// trie atomically without the handler knowing.
type SubnetOverrideSource interface {
	// MatchAll visits every prefix containing ip, longest-prefix-first, and
	// returns the first value accept approves. Rejecting a candidate lets the
	// search continue to a less specific match.
	MatchAll(ip net.IP, accept func(SubnetOverride) bool) (SubnetOverride, bool)
	// Lookup returns the rule stored at exactly network, if accept approves it.
	// No covering or more-specific prefix is considered, so a rejected candidate
	// is simply a miss.
	Lookup(network *net.IPNet, accept func(SubnetOverride) bool) (SubnetOverride, bool)
	// Len reports how many rules are held.
	Len() int
}

// SubnetOverride pairs a parsed CIDR network with its Override rule.
type SubnetOverride struct {
	Network  *net.IPNet
	Override Override
}

// subnetEntry is the JSON representation of a subnet override before parsing.
type subnetEntry struct {
	Subnet     string `json:"subnet"`
	Host       string `json:"host"`
	Tier       string `json:"tier"`
	Expiration string `json:"expiration"`
}

// Overrides is a struct that holds v4 and v6 list of overrides.
// The keys of the MAC maps are MAC address strings.
// The subnet slices hold CIDR-based overrides matched longest-prefix-first.
type Overrides struct {
	V4        map[string]Override `json:"v4"`
	V6        map[string]Override `json:"v6"`
	V4Subnets []subnetEntry       `json:"v4_subnets"`
	V6Subnets []subnetEntry       `json:"v6_subnets"`
}

// LoadConfig will take the path of the json file, the path of the override json
// file, an integer version and a ConfigProvider and will return a pointer to
// a Config object.
func LoadConfig(path, overridesPath string, version int, provider ConfigProvider) (*Config, error) {
	file, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	overridesFile := []byte{}
	// path length of 0 means we aren't using overrides
	if len(overridesPath) != 0 {
		if overridesFile, err = os.ReadFile(overridesPath); err != nil {
			return nil, err
		}
	}
	return ParseConfig(file, overridesFile, version, provider)
}

// ParseConfig will take JSON config files, a version and a ConfigProvider,
// and return a pointer to a Config struct
func ParseConfig(jsonConfig, jsonOverrides []byte, version int, provider ConfigProvider) (*Config, error) {
	var combined combinedconfigSpec
	if err := json.Unmarshal(jsonConfig, &combined); err != nil {
		glog.Errorf("Failed to parse JSON: %s", err)
		return nil, err
	}
	var spec configSpec
	switch version {
	case 4:
		spec = combined.V4
	case 6:
		spec = combined.V6
	}

	var overrides map[string]Override
	var subnetOverrides *lpm.Trie[SubnetOverride]
	if len(jsonOverrides) == 0 {
		overrides = make(map[string]Override)
		empty, err := lpm.New[SubnetOverride](trieWidth(version))
		if err != nil {
			return nil, err
		}
		subnetOverrides = empty
	} else {
		var err error
		overrides, subnetOverrides, err = parseOverrides(jsonOverrides, version)
		if err != nil {
			glog.Errorf("Failed to load overrides: %s", err)
			return nil, err
		}
	}
	glog.Infof("Loaded %d MAC override(s) and %d subnet override(s)", len(overrides), subnetOverrides.Len())
	return newConfig(&spec, overrides, subnetOverrides, provider)
}

// WatchConfig will keep watching for changes to both config and override json
// files. It uses fsnotify library (it uses inotify in Linux), and call
// LoadConfig when it an inotify event signals the modification of the json
// files.
func WatchConfig(
	configPath, overridesPath string, version int, provider ConfigProvider,
) (chan *Config, error) {
	configChan := make(chan *Config)

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}

	// strings containing the real path of a config files, if they are symlinks
	var realConfigPath string
	var realOverridesPath string

	err = watcher.Add(filepath.Dir(configPath))
	if err != nil {
		return nil, err
	}
	realConfigPath, err = filepath.EvalSymlinks(configPath)
	if err == nil {
		// configPath is a symlink, also watch the pointee
		err = watcher.Add(realConfigPath)
		if err != nil {
			return nil, err
		}
	}

	// setup watcher on overrides file if present
	if len(overridesPath) > 0 {
		err = watcher.Add(filepath.Dir(overridesPath))
		if err != nil {
			return nil, err
		}
		realOverridesPath, err = filepath.EvalSymlinks(overridesPath)
		if err == nil {
			// overridesPath is a symlink, also watch the pointee
			err = watcher.Add(realOverridesPath)
			if err != nil {
				return nil, err
			}
		}
	}

	// watch for fsnotify events
	go func() {
		for {
			select {
			case ev := <-watcher.Events:
				// ignore Remove events
				if ev.Op&fsnotify.Remove == fsnotify.Remove {
					continue
				}
				// only care about symlinks and target of symlinks
				if ev.Name == overridesPath || ev.Name == configPath ||
					ev.Name == realOverridesPath || ev.Name == realConfigPath {
					glog.Infof("Configuration file changed (%s), reloading", ev)
					config, err := LoadConfig(
						configPath, overridesPath, version, provider)
					if err != nil {
						// Keep serving the previous config. A typo in a live
						// relay's config file must not take the process down;
						// startup validation is where a bad file is fatal.
						glog.Errorf("Failed to reload config, continuing with the previous one: %s", err)
						continue
					}
					configChan <- config
				}
			case err := <-watcher.Errors:
				glog.Errorf("fsnotify error: %s", err)
			}
		}
	}()

	return configChan, nil
}

// configSpec holds the raw json configuration.
type configSpec struct {
	Path       string
	Version    int    `json:"version"`
	ListenAddr string `json:"listen_addr"`
	// ListenAddrs is a pointer so an ABSENT key (nil) is told apart from an
	// explicit empty list, which is legal and means "serve no DHCP".
	ListenAddrs          *[]string       `json:"listen_addrs"`
	Port                 int             `json:"port"`
	AlgorithmName        string          `json:"algorithm"`
	UpdateServerInterval int             `json:"update_server_interval"`
	PacketBufSize        int             `json:"packet_buf_size"`
	HostSourcer          string          `json:"host_sourcer"`
	RCRatio              uint32          `json:"rc_ratio"`
	StableAllDown        string          `json:"stable_all_down"`
	RCAllDown            string          `json:"rc_all_down"`
	Extras               json.RawMessage `json:"extras"`
	CacheSize            int             `json:"throttle_cache_size"`
	CacheRate            int             `json:"throttle_cache_rate"`
	Rate                 int             `json:"throttle_rate"`
	ReplyAddr            string          `json:"reply_addr"`
}

type combinedconfigSpec struct {
	V4 configSpec `json:"v4"`
	V6 configSpec `json:"v6"`
}

func (c *configSpec) sourcer(provider ConfigProvider) (DHCPServerSourcer, error) {
	// Load the DHCPServerSourcer implementation
	sourcerInfo := strings.Split(c.HostSourcer, ":")
	sourcerType := sourcerInfo[0]
	stable := sourcerInfo[1]
	rc := ""
	if strings.Contains(sourcerInfo[1], ",") {
		sourcerArgs := strings.Split(sourcerInfo[1], ",")
		stable = sourcerArgs[0]
		rc = sourcerArgs[1]
	}
	switch sourcerType {

	default:
		return provider.NewHostSourcer(sourcerType, sourcerInfo[1], c.Version)

	case "file":
		sourcer, err := NewFileSourcer(stable, rc, c.Version)
		if err != nil {
			glog.Fatalf("Can't load FileSourcer")
		}
		return sourcer, err
	}
}

func (c *configSpec) algorithm(provider ConfigProvider) (DHCPBalancingAlgorithm, error) {
	// Balancing algorithms coming with the dhcplb source code
	modulo := new(modulo)
	rr := new(roundRobin)
	rv := new(rendezvous)
	algorithms := map[string]DHCPBalancingAlgorithm{
		modulo.Name(): modulo,
		rr.Name():     rr,
		rv.Name():     rv,
	}
	// load other non default algorithms from the ConfigProvider
	providedAlgo, err := provider.NewDHCPBalancingAlgorithm(c.Version)
	if err != nil {
		glog.Fatalf("Provided load balancing implementation error: %s", err)
	}
	if providedAlgo != nil {
		if _, exists := algorithms[providedAlgo.Name()]; exists {
			glog.Fatalf("Algorithm name %s exists already, pick another name.", providedAlgo.Name())

		}
		algorithms[providedAlgo.Name()] = providedAlgo
	}
	lb, ok := algorithms[c.AlgorithmName]
	if !ok {
		supported := []string{}
		for k := range algorithms {
			supported = append(supported, k)
		}
		glog.Fatalf(
			"'%s' is not a supported balancing algorithm. "+
				"Supported balancing algorithms are: %v",
			c.AlgorithmName, supported)
		return nil, fmt.Errorf(
			"'%s' is not a supported balancing algorithm", c.AlgorithmName)
	}
	if c.Version == 6 && lb.Name() == rendezvousName {
		return nil, fmt.Errorf("algorithm %q is DHCPv4-only: DHCPv6 Server ID "+
			"routing is not implemented; use xid or rr in the v6 block", rendezvousName)
	}
	stableAllDown, err := ParseAllDownPolicy(c.StableAllDown)
	if err != nil {
		return nil, fmt.Errorf("stable_all_down: %w", err)
	}
	rcAllDown, err := ParseAllDownPolicy(c.RCAllDown)
	if err != nil {
		return nil, fmt.Errorf("rc_all_down: %w", err)
	}
	if stableAllDown == AllDownFallThrough || rcAllDown == AllDownFallThrough {
		return nil, fmt.Errorf("all-down policy fallthrough is for tiers only: the " +
			"stable and RC pools are the last selection stage")
	}
	if a, ok := lb.(allDownAware); ok {
		a.setAllDown(stableAllDown, rcAllDown)
	} else if stableAllDown != AllDownOpen || rcAllDown != AllDownOpen {
		return nil, fmt.Errorf("stable_all_down and rc_all_down need algorithm %q, "+
			"the only one that consults backend health", rendezvousName)
	}
	lb.SetRCRatio(c.RCRatio)
	return lb, nil
}

func newConfig(spec *configSpec, overrides map[string]Override, subnetOverrides *lpm.Trie[SubnetOverride], provider ConfigProvider) (*Config, error) {
	if spec.Version != 4 && spec.Version != 6 {
		return nil, fmt.Errorf("supported version: 4, 6 - not %d", spec.Version)
	}

	addrs, err := parseListenAddrs(spec)
	if err != nil {
		return nil, err
	}

	algo, err := spec.algorithm(provider)
	if err != nil {
		return nil, err
	}
	sourcer, err := spec.sourcer(provider)
	if err != nil {
		return nil, err
	}

	// extras
	extras, err := provider.ParseExtras(spec.Extras)
	if err != nil {
		return nil, err
	}
	handler, err := provider.NewHandler(extras, spec.Version)
	if err != nil {
		return nil, err
	}

	return &Config{
		Version:   spec.Version,
		Addrs:     addrs,
		Algorithm: algo,
		ServerUpdateInterval: time.Duration(
			spec.UpdateServerInterval) * time.Second,
		PacketBufSize:   spec.PacketBufSize,
		Handler:         handler,
		HostSourcer:     sourcer,
		RCRatio:         spec.RCRatio,
		Overrides:       overrides,
		SubnetOverrides: subnetOverrides,
		Extras:          extras,
		CacheSize:       spec.CacheSize,
		CacheRate:       spec.CacheRate,
		Rate:            spec.Rate,
		ReplyAddr:       &net.UDPAddr{IP: net.ParseIP(spec.ReplyAddr)},
	}, nil
}

// parseListenAddrs resolves the listen set for one family block.
//
// listen_addrs, when present, is a list of SPECIFIC addresses -- anycast VIPs
// that may not exist on the host yet, since every socket is bound with
// FREEBIND. The legacy single listen_addr is still read when listen_addrs is
// absent, and may be the wildcard. Both present is refused rather than
// guessed at.
func parseListenAddrs(spec *configSpec) ([]*net.UDPAddr, error) {
	if spec.ListenAddrs == nil {
		ip := net.ParseIP(spec.ListenAddr)
		if ip == nil {
			return nil, fmt.Errorf("unable to parse IP %q", spec.ListenAddr)
		}
		return []*net.UDPAddr{{IP: ip, Port: spec.Port}}, nil
	}
	if spec.ListenAddr != "" {
		return nil, fmt.Errorf("both listen_addr and listen_addrs are set; use one")
	}
	seen := make(map[string]bool, len(*spec.ListenAddrs))
	addrs := make([]*net.UDPAddr, 0, len(*spec.ListenAddrs))
	for _, raw := range *spec.ListenAddrs {
		ip := net.ParseIP(strings.TrimSpace(raw))
		if ip == nil {
			return nil, fmt.Errorf("listen_addrs: unable to parse IP %q", raw)
		}
		if ip.IsUnspecified() {
			return nil, fmt.Errorf("listen_addrs: %q is the wildcard; list specific "+
				"addresses, or use listen_addr for a wildcard bind", raw)
		}
		is4 := ip.To4() != nil
		if spec.Version == 4 && !is4 {
			return nil, fmt.Errorf("listen_addrs: %q is not an IPv4 address", raw)
		}
		if spec.Version == 6 && is4 {
			return nil, fmt.Errorf("listen_addrs: %q is not an IPv6 address", raw)
		}
		key := ip.String()
		if seen[key] {
			return nil, fmt.Errorf("listen_addrs: %s is listed twice", key)
		}
		seen[key] = true
		addrs = append(addrs, &net.UDPAddr{IP: ip, Port: spec.Port})
	}
	return addrs, nil
}

func parseOverrides(file []byte, version int) (map[string]Override, *lpm.Trie[SubnetOverride], error) {
	var raw Overrides
	if err := json.Unmarshal(file, &raw); err != nil {
		glog.Errorf("Failed to parse JSON: %s", err)
		return nil, nil, err
	}

	var macMap map[string]Override
	var rawSubnets []subnetEntry
	switch version {
	case 4:
		macMap = raw.V4
		rawSubnets = raw.V4Subnets
	case 6:
		macMap = raw.V6
		rawSubnets = raw.V6Subnets
	default:
		return nil, nil, fmt.Errorf("unsupported version %d, must be 4|6", version)
	}

	// Normalise and validate MAC overrides. Lookups use
	// net.HardwareAddr.String(), so a key spelled any other way would silently
	// never match; rebuilding the map on the canonical form removes that trap.
	macs := make(map[string]Override, len(macMap))
	for raw, o := range macMap {
		hw, err := net.ParseMAC(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid MAC %q in overrides: %w", raw, err)
		}
		if err := validateOverride(o, version); err != nil {
			return nil, nil, fmt.Errorf("invalid override for MAC %q: %w", raw, err)
		}
		key := hw.String()
		if _, dup := macs[key]; dup {
			return nil, nil, fmt.Errorf("duplicate MAC override for %s (second spelling %q)", key, raw)
		}
		macs[key] = o
	}

	subnets, err := lpm.New[SubnetOverride](trieWidth(version))
	if err != nil {
		return nil, nil, err
	}
	for _, e := range rawSubnets {
		_, network, err := net.ParseCIDR(e.Subnet)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid subnet %q: %w", e.Subnet, err)
		}
		o := Override{
			Host:       e.Host,
			Tier:       e.Tier,
			Expiration: e.Expiration,
		}
		if err := validateOverride(o, version); err != nil {
			return nil, nil, fmt.Errorf("invalid override for subnet %q: %w", e.Subnet, err)
		}
		// Insert enforces that the CIDR's family matches the configured version
		// and that the same subnet is not declared twice.
		if err := subnets.Insert(network, SubnetOverride{Network: network, Override: o}); err != nil {
			return nil, nil, fmt.Errorf("invalid override for subnet %q: %w", e.Subnet, err)
		}
	}

	return macs, subnets, nil
}

// trieWidth returns the prefix-key width in bits for a dhcplb version.
func trieWidth(version int) uint8 {
	if version == 6 {
		return 128
	}
	return 32
}

// validateOverride checks that an override rule routes somewhere (host or tier)
// and that a host, if given, is a parseable IP of the configured family. A host
// of the wrong family would otherwise be sent traffic on the wrong port.
func validateOverride(o Override, version int) error {
	if o.Host == "" && o.Tier == "" {
		return fmt.Errorf("override has neither host nor tier")
	}
	if o.Host == "" {
		return nil
	}
	ip := net.ParseIP(o.Host)
	if ip == nil {
		return fmt.Errorf("host %q is not a valid IP address", o.Host)
	}
	if version == 4 && ip.To4() == nil {
		return fmt.Errorf("host %q is not an IPv4 address", o.Host)
	}
	if version == 6 && ip.To4() != nil {
		return fmt.Errorf("host %q is not an IPv6 address", o.Host)
	}
	return nil
}
