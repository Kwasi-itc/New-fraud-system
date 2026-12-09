package geoip

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// The tests below build a tiny MaxMind DB (MMDB v2) fixture at test time with
// a minimal encoder, instead of downloading or committing a vendor database.
// Networks use the RFC 5737 documentation ranges and ASNs from the RFC 5398
// documentation block, so no real network ownership data is involved.

type fixtureNetwork struct {
	prefix netip.Prefix
	record map[string]any
}

// writeFixtureMMDB writes an IPv4-only (ip_version 4), 24-bit record MMDB.
func writeFixtureMMDB(t *testing.T, databaseType string, networks []fixtureNetwork) string {
	t.Helper()
	type node struct{ records [2]int } // >=0 node index; -1 empty; <= -2 data index -(i+2)
	nodes := []node{{records: [2]int{-1, -1}}}
	var data bytes.Buffer
	dataOffsets := make([]int, len(networks))
	for i, network := range networks {
		dataOffsets[i] = data.Len()
		encodeMMDBValue(t, &data, network.record)
	}
	for i, network := range networks {
		if !network.prefix.Addr().Is4() {
			t.Fatalf("fixture supports IPv4 only: %s", network.prefix)
		}
		addr := network.prefix.Addr().As4()
		bits := network.prefix.Bits()
		current := 0
		for depth := 0; depth < bits; depth++ {
			bit := int(addr[depth/8]>>(7-depth%8)) & 1
			if depth == bits-1 {
				nodes[current].records[bit] = -(i + 2)
				break
			}
			next := nodes[current].records[bit]
			if next < 0 {
				nodes = append(nodes, node{records: [2]int{-1, -1}})
				next = len(nodes) - 1
				nodes[current].records[bit] = next
			}
			current = next
		}
	}
	nodeCount := len(nodes)
	var out bytes.Buffer
	for _, n := range nodes {
		for _, record := range n.records {
			value := nodeCount // empty
			switch {
			case record >= 0:
				value = record
			case record <= -2:
				value = nodeCount + 16 + dataOffsets[-record-2]
			}
			out.Write([]byte{byte(value >> 16), byte(value >> 8), byte(value)})
		}
	}
	out.Write(make([]byte, 16))
	out.Write(data.Bytes())
	out.WriteString("\xab\xcd\xefMaxMind.com")
	encodeMMDBValue(t, &out, map[string]any{
		"binary_format_major_version": uint16(2),
		"binary_format_minor_version": uint16(0),
		"build_epoch":                 uint64(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Unix()),
		"database_type":               databaseType,
		"description":                 map[string]any{"en": "Test fixture"},
		"ip_version":                  uint16(4),
		"languages":                   []any{"en"},
		"node_count":                  uint32(nodeCount),
		"record_size":                 uint16(24),
	})
	path := filepath.Join(t.TempDir(), "fixture.mmdb")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeMMDBControl(buf *bytes.Buffer, typeNumber, size int) {
	var sizeBits int
	var extra []byte
	switch {
	case size < 29:
		sizeBits = size
	case size < 29+256:
		sizeBits, extra = 29, []byte{byte(size - 29)}
	default:
		value := size - 285
		sizeBits, extra = 30, []byte{byte(value >> 8), byte(value)}
	}
	if typeNumber <= 7 {
		buf.WriteByte(byte(typeNumber<<5 | sizeBits))
	} else {
		buf.WriteByte(byte(sizeBits))
		buf.WriteByte(byte(typeNumber - 7))
	}
	buf.Write(extra)
}

func writeMMDBUint(buf *bytes.Buffer, typeNumber int, value uint64) {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], value)
	trimmed := bytes.TrimLeft(raw[:], "\x00")
	writeMMDBControl(buf, typeNumber, len(trimmed))
	buf.Write(trimmed)
}

func encodeMMDBValue(t *testing.T, buf *bytes.Buffer, value any) {
	t.Helper()
	switch typed := value.(type) {
	case string:
		writeMMDBControl(buf, 2, len(typed))
		buf.WriteString(typed)
	case uint16:
		writeMMDBUint(buf, 5, uint64(typed))
	case uint32:
		writeMMDBUint(buf, 6, uint64(typed))
	case uint64:
		writeMMDBUint(buf, 9, typed)
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		writeMMDBControl(buf, 7, len(keys))
		for _, key := range keys {
			encodeMMDBValue(t, buf, key)
			encodeMMDBValue(t, buf, typed[key])
		}
	case []any:
		writeMMDBControl(buf, 11, len(typed))
		for _, item := range typed {
			encodeMMDBValue(t, buf, item)
		}
	default:
		t.Fatalf("fixture encoder does not support %T", value)
	}
}

func TestASNLookupWithFixtureMMDB(t *testing.T) {
	t.Parallel()
	path := writeFixtureMMDB(t, "Fixture-ASN", []fixtureNetwork{
		{prefix: netip.MustParsePrefix("203.0.113.0/24"), record: map[string]any{"autonomous_system_number": uint32(64500), "autonomous_system_organization": "Example Hosting Ltd"}},
		{prefix: netip.MustParsePrefix("198.51.100.128/25"), record: map[string]any{"autonomous_system_number": uint32(64501), "autonomous_system_organization": "Example Residential ISP"}},
	})
	lookup, err := OpenASNMMDB(path)
	if err != nil {
		t.Fatalf("OpenASNMMDB() error = %v", err)
	}
	t.Cleanup(func() { _ = lookup.Close() })
	if lookup.DatabaseType() != "Fixture-ASN" {
		t.Fatalf("database type = %q", lookup.DatabaseType())
	}

	owner, found, err := lookup.LookupNetworkOwner(context.Background(), netip.MustParseAddr("203.0.113.77"))
	if err != nil || !found {
		t.Fatalf("lookup = %#v, %v, %v", owner, found, err)
	}
	if owner.ASN != 64500 || owner.Organization != "Example Hosting Ltd" || owner.Network != "203.0.113.0/24" || owner.DatabaseBuildTime.IsZero() {
		t.Fatalf("owner = %#v", owner)
	}
	owner, found, err = lookup.LookupNetworkOwner(context.Background(), netip.MustParseAddr("::ffff:198.51.100.200"))
	if err != nil || !found || owner.ASN != 64501 || owner.Address != "198.51.100.200" {
		t.Fatalf("IPv4-mapped lookup = %#v, %v, %v", owner, found, err)
	}
	owner, found, err = lookup.LookupNetworkOwner(context.Background(), netip.MustParseAddr("198.51.100.1"))
	if err != nil || found || owner.ASN != 0 {
		t.Fatalf("address outside fixture networks = %#v, %v, %v; want not found", owner, found, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := lookup.LookupNetworkOwner(ctx, netip.MustParseAddr("203.0.113.1")); err == nil {
		t.Fatal("cancelled context was ignored")
	}
}

func TestOpenASNMMDBRejectsMissingOrInvalidFiles(t *testing.T) {
	t.Parallel()
	if _, err := OpenASNMMDB(""); err == nil {
		t.Fatal("empty path accepted")
	}
	if _, err := OpenASNMMDB(filepath.Join(t.TempDir(), "missing.mmdb")); err == nil {
		t.Fatal("missing file accepted")
	}
	garbage := filepath.Join(t.TempDir(), "garbage.mmdb")
	if err := os.WriteFile(garbage, []byte("not an mmdb"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenASNMMDB(garbage); err == nil {
		t.Fatal("invalid file accepted")
	}
	var closed *ASNLookup
	if _, _, err := closed.LookupNetworkOwner(context.Background(), netip.MustParseAddr("203.0.113.1")); err == nil {
		t.Fatal("nil lookup did not fail")
	}
}

// The same fixture writer also exercises the existing city lookup, which
// previously had only an environment-gated test.
func TestCityLookupWithFixtureMMDB(t *testing.T) {
	t.Parallel()
	path := writeFixtureMMDB(t, "Fixture-City", []fixtureNetwork{{
		prefix: netip.MustParsePrefix("192.0.2.0/24"),
		record: map[string]any{
			"continent": map[string]any{"code": "AF"},
			"country":   map[string]any{"iso_code": "GH", "names": map[string]any{"en": "Ghana"}},
		},
	}})
	lookup, err := OpenMMDB(path, "en")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lookup.Close() })
	location, found, err := lookup.Lookup(context.Background(), netip.MustParseAddr("192.0.2.10"))
	if err != nil || !found || location.CountryCode != "GH" || location.CountryName != "Ghana" || location.ContinentCode != "AF" {
		t.Fatalf("city lookup = %#v, %v, %v", location, found, err)
	}
}
