package ports

import (
	"context"
	"net/netip"
	"time"
)

// NetworkOwner is a provider-neutral view of the autonomous system that
// announces an IP address, read from a local network-owner (ASN) database.
type NetworkOwner struct {
	Address           string    `json:"address"`
	Network           string    `json:"network,omitempty"`
	ASN               uint32    `json:"asn,omitempty"`
	Organization      string    `json:"organization,omitempty"`
	DatabaseType      string    `json:"database_type,omitempty"`
	DatabaseBuildTime time.Time `json:"database_build_time,omitempty"`
}

// NetworkOwnerLookup keeps the rule evaluator independent of a particular
// MMDB implementation or data vendor. found is false when the database has no
// record for the address.
type NetworkOwnerLookup interface {
	LookupNetworkOwner(ctx context.Context, address netip.Addr) (owner NetworkOwner, found bool, err error)
}
