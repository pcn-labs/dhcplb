/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package main

import (
	"encoding/json"
	"fmt"

	dhcplb "github.com/meta/dhcplb/lib"
	"github.com/meta/dhcplb/lib/pgstore"
)

// sourcerTypePG is the host_sourcer prefix selecting the PostgreSQL-backed
// sourcer, as in "host_sourcer": "pg:".
const sourcerTypePG = "pg"

// DefaultConfigProvider holds configuration for the server.
//
// When a PostgreSQL override store is configured it is supplied here, which is
// what keeps pgx out of the lib package: configSpec.sourcer routes unknown
// sourcer types to the provider, and the provider lives in main where importing
// pgstore creates no cycle.
type DefaultConfigProvider struct {
	store *pgstore.Store
}

// NewDefaultConfigProvider returns a provider with no override store, so
// host_sourcer must name a sourcer the lib package can build itself.
func NewDefaultConfigProvider() *DefaultConfigProvider {
	return &DefaultConfigProvider{}
}

// NewPGConfigProvider returns a provider that resolves "pg:" host sourcers from
// the given store.
func NewPGConfigProvider(store *pgstore.Store) *DefaultConfigProvider {
	return &DefaultConfigProvider{store: store}
}

// NewHostSourcer returns a dhcplb.DHCPServerSourcer interface.
//
// The default config loader builds a FileSourcer by itself, so "file:" never
// reaches here. A "pg:" sourcer resolves to the override store, which serves the
// stable pool, the RC pool and tier lookups from one atomically published
// snapshot.
//
// The NewHostSourcer function is passed values from the host_sourcer json
// config option with the sourcerType being the part of the string before
// the : and args the remaining portion.
// ex: file:hosts-v4.txt,hosts-v4-rc.txt in the json config file will have
// sourcerType="file" and args="hosts-v4.txt,hosts-v4-rc.txt".
func (h DefaultConfigProvider) NewHostSourcer(
	sourcerType, args string, version int,
) (dhcplb.DHCPServerSourcer, error) {
	if sourcerType != sourcerTypePG {
		return nil, nil
	}
	if h.store == nil {
		return nil, fmt.Errorf(
			"host_sourcer %q requires a PostgreSQL override store: set the DSN "+
				"environment variable named by -pg-dsn-env (default %s)",
			sourcerType+":"+args, defaultDSNEnv)
	}
	return h.store.Sourcer(), nil
}

// ParseExtras is used to return extra config. Here we return nil because we
// don't need any extra configuration in the opensource version of dhcplb.
func (h DefaultConfigProvider) ParseExtras(data json.RawMessage) (interface{}, error) {
	return nil, nil
}

// NewDHCPBalancingAlgorithm returns a DHCPBalancingAlgorithm implementation.
// This can be used if you need to create your own balancing algorithm and
// integrate it with your infra without necesarily having to realase your code
// to github.
func (h DefaultConfigProvider) NewDHCPBalancingAlgorithm(version int) (dhcplb.DHCPBalancingAlgorithm, error) {
	return nil, nil
}

// NewHandler takes an interface with extra configurations and returns a
// Handler used for serving DHCP requests. It is only needed when using dhcplb
// in server mode.
func (h DefaultConfigProvider) NewHandler(extras interface{}, version int) (dhcplb.Handler, error) {
	return nil, nil
}
