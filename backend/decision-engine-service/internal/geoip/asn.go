package geoip

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"

	"github.com/Kwasi-itc/New-fraud-system/backend/decision-engine-service/internal/ports"
)

// ASNLookup reads a local network-owner MMDB file. It expects the
// GeoLite2-ASN record layout (autonomous_system_number,
// autonomous_system_organization), which is also used by ASN databases that
// publish a GeoLite2-ASN compatible format. No file is bundled or downloaded;
// the operator supplies it and is responsible for its licence terms.
type ASNLookup struct {
	reader *maxminddb.Reader
}

type asnRecord struct {
	Number       uint32 `maxminddb:"autonomous_system_number"`
	Organization string `maxminddb:"autonomous_system_organization"`
}

func OpenASNMMDB(path string) (*ASNLookup, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("ASN MMDB path is empty")
	}
	reader, err := maxminddb.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open ASN MMDB %q: %w", path, err)
	}
	if strings.TrimSpace(reader.Metadata.DatabaseType) == "" {
		_ = reader.Close()
		return nil, fmt.Errorf("open ASN MMDB %q: database type metadata is empty", path)
	}
	return &ASNLookup{reader: reader}, nil
}

func (l *ASNLookup) LookupNetworkOwner(ctx context.Context, address netip.Addr) (ports.NetworkOwner, bool, error) {
	startedAt := time.Now()
	if l == nil || l.reader == nil {
		return ports.NetworkOwner{}, false, fmt.Errorf("ASN MMDB reader is not configured")
	}
	if err := ctx.Err(); err != nil {
		return ports.NetworkOwner{}, false, err
	}
	if !address.IsValid() {
		return ports.NetworkOwner{}, false, fmt.Errorf("invalid IP address")
	}
	normalized := address.Unmap()
	result := l.reader.Lookup(normalized)
	if err := result.Err(); err != nil {
		return ports.NetworkOwner{}, false, fmt.Errorf("lookup network owner for %s: %w", address, err)
	}
	owner := ports.NetworkOwner{
		Address:           normalized.String(),
		DatabaseType:      l.reader.Metadata.DatabaseType,
		DatabaseBuildTime: l.reader.Metadata.BuildTime(),
	}
	if !result.Found() {
		return owner, false, nil
	}
	var record asnRecord
	if err := result.Decode(&record); err != nil {
		return ports.NetworkOwner{}, false, fmt.Errorf("decode network owner for %s: %w", address, err)
	}
	owner.Network = result.Prefix().String()
	owner.ASN = record.Number
	owner.Organization = strings.TrimSpace(record.Organization)
	slog.Debug("asn_mmdb_lookup_completed",
		"normalized_ip", owner.Address,
		"network", owner.Network,
		"asn", owner.ASN,
		"database_type", owner.DatabaseType,
		"duration_micros", time.Since(startedAt).Microseconds(),
	)
	return owner, true, nil
}

func (l *ASNLookup) Close() error {
	if l == nil || l.reader == nil {
		return nil
	}
	err := l.reader.Close()
	l.reader = nil
	return err
}

func (l *ASNLookup) DatabaseType() string {
	if l == nil || l.reader == nil {
		return ""
	}
	return l.reader.Metadata.DatabaseType
}
