package cassandra

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	SimpleStrategyClass          = "SimpleStrategy"
	NetworkTopologyStrategyClass = "NetworkTopologyStrategy"
	LocalStrategyClass           = "LocalStrategy"
)

var replicationDCNameRegexp = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// Replication is a strictly parsed Cassandra replication map.
type Replication struct {
	Class       string
	SimpleRF    int
	DataCenters map[string]int
}

func normalizeReplicationClass(raw string) string {
	value := unquoteReplicationValue(strings.TrimSpace(raw))
	if idx := strings.LastIndex(value, "."); idx >= 0 {
		value = value[idx+1:]
	}
	return value
}

// ParseCQLReplication parses a strict CQL replication map such as
// {'class':'SimpleStrategy','replication_factor':'3'}.
func ParseCQLReplication(value string) (*Replication, error) {
	s := strings.TrimSpace(value)
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return nil, fmt.Errorf("replication must be a CQL map enclosed in braces")
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return nil, fmt.Errorf("replication map is empty")
	}
	entries, err := splitReplicationTopLevel(inner, ',')
	if err != nil {
		return nil, err
	}
	raw := map[string]string{}
	for _, entry := range entries {
		parts, err := splitReplicationTopLevel(entry, ':')
		if err != nil {
			return nil, err
		}
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid replication entry %q", strings.TrimSpace(entry))
		}
		key := unquoteReplicationValue(strings.TrimSpace(parts[0]))
		val := unquoteReplicationValue(strings.TrimSpace(parts[1]))
		if key == "" || val == "" {
			return nil, fmt.Errorf("empty replication key or value")
		}
		if _, exists := raw[key]; exists {
			return nil, fmt.Errorf("duplicate replication key %q", key)
		}
		raw[key] = val
	}
	classRaw, ok := raw["class"]
	if !ok || strings.TrimSpace(classRaw) == "" {
		return nil, fmt.Errorf("replication class is required")
	}
	class := normalizeReplicationClass(classRaw)
	switch class {
	case SimpleStrategyClass:
		rfRaw, ok := raw["replication_factor"]
		if !ok {
			return nil, fmt.Errorf("replication_factor is required for SimpleStrategy")
		}
		rf, err := parseReplicationPositiveInt(rfRaw)
		if err != nil {
			return nil, fmt.Errorf("invalid replication_factor: %w", err)
		}
		for key := range raw {
			if key != "class" && key != "replication_factor" {
				return nil, fmt.Errorf("unexpected key %q for SimpleStrategy", key)
			}
		}
		return &Replication{Class: SimpleStrategyClass, SimpleRF: rf}, nil
	case NetworkTopologyStrategyClass:
		dcs := map[string]int{}
		for key, val := range raw {
			if key == "class" {
				continue
			}
			if !replicationDCNameRegexp.MatchString(key) {
				return nil, fmt.Errorf("invalid data center name %q", key)
			}
			rf, err := parseReplicationPositiveInt(val)
			if err != nil {
				return nil, fmt.Errorf("invalid replication factor for data center %q: %w", key, err)
			}
			dcs[key] = rf
		}
		if len(dcs) == 0 {
			return nil, fmt.Errorf("NetworkTopologyStrategy requires at least one data center")
		}
		return &Replication{Class: NetworkTopologyStrategyClass, DataCenters: dcs}, nil
	case LocalStrategyClass:
		return nil, fmt.Errorf("LocalStrategy cannot be used for application keyspaces")
	default:
		return nil, fmt.Errorf("unsupported replication class %q", classRaw)
	}
}

// Format returns canonical CQL replication syntax.
func (r *Replication) Format() string {
	switch r.Class {
	case SimpleStrategyClass:
		return fmt.Sprintf("{'class': '%s', 'replication_factor': '%d'}", SimpleStrategyClass, r.SimpleRF)
	case NetworkTopologyStrategyClass:
		names := make([]string, 0, len(r.DataCenters))
		for dc := range r.DataCenters {
			names = append(names, dc)
		}
		sort.Strings(names)
		parts := []string{fmt.Sprintf("'class': '%s'", NetworkTopologyStrategyClass)}
		for _, dc := range names {
			parts = append(parts, fmt.Sprintf("'%s': '%d'", dc, r.DataCenters[dc]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	default:
		return ""
	}
}

// ValidateReplicationAgainstDefault rejects malformed, LocalStrategy, and
// below-default replication settings, returning canonical CQL on success.
func ValidateReplicationAgainstDefault(requestedRaw, defaultRaw string) (string, error) {
	requested, err := ParseCQLReplication(requestedRaw)
	if err != nil {
		return "", fmt.Errorf("invalid requested replication: %w", err)
	}
	defaultRepl, err := ParseCQLReplication(defaultRaw)
	if err != nil {
		return "", fmt.Errorf("invalid default replication topology: %w", err)
	}
	switch requested.Class {
	case SimpleStrategyClass:
		switch defaultRepl.Class {
		case SimpleStrategyClass:
			if requested.SimpleRF < defaultRepl.SimpleRF {
				return "", fmt.Errorf("requested SimpleStrategy RF %d is lower than default RF %d", requested.SimpleRF, defaultRepl.SimpleRF)
			}
		case NetworkTopologyStrategyClass:
			return "", fmt.Errorf("SimpleStrategy cannot be used when default replication is NetworkTopologyStrategy")
		default:
			return "", fmt.Errorf("unsupported default replication class %q", defaultRepl.Class)
		}
	case NetworkTopologyStrategyClass:
		switch defaultRepl.Class {
		case NetworkTopologyStrategyClass:
			for dc, defaultRF := range defaultRepl.DataCenters {
				reqRF, ok := requested.DataCenters[dc]
				if !ok {
					return "", fmt.Errorf("requested replication is missing data center %q", dc)
				}
				if reqRF < defaultRF {
					return "", fmt.Errorf("requested RF %d for data center %q is lower than default RF %d", reqRF, dc, defaultRF)
				}
			}
		case SimpleStrategyClass:
			for dc, rf := range requested.DataCenters {
				if rf < defaultRepl.SimpleRF {
					return "", fmt.Errorf("requested RF %d for data center %q is lower than default RF %d", rf, dc, defaultRepl.SimpleRF)
				}
			}
		default:
			return "", fmt.Errorf("unsupported default replication class %q", defaultRepl.Class)
		}
	default:
		return "", fmt.Errorf("unsupported replication class %q", requested.Class)
	}
	return requested.Format(), nil
}

func splitReplicationTopLevel(s string, delimiter rune) ([]string, error) {
	var parts []string
	var current strings.Builder
	var quote rune
	escaped := false
	for _, r := range s {
		if escaped {
			current.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != 0 {
			current.WriteRune(r)
			escaped = true
			continue
		}
		if quote != 0 {
			current.WriteRune(r)
			if r == quote {
				quote = 0
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			current.WriteRune(r)
			continue
		}
		if r == delimiter {
			parts = append(parts, current.String())
			current.Reset()
			continue
		}
		current.WriteRune(r)
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in replication map")
	}
	parts = append(parts, current.String())
	return parts, nil
}

func unquoteReplicationValue(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func parseReplicationPositiveInt(raw string) (int, error) {
	value := strings.TrimSpace(unquoteReplicationValue(raw))
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("must be an integer")
	}
	if n < 1 {
		return 0, fmt.Errorf("must be >= 1")
	}
	return n, nil
}
