package cassandra

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const (
	simpleStrategy       = "SimpleStrategy"
	networkStrategy      = "NetworkTopologyStrategy"
	replicationFactorKey = "replication_factor"
)

type replication struct {
	class string
	rf    map[string]int
}

func parseReplication(value string) (replication, error) {
	s := strings.TrimSpace(value)
	if s == "" {
		return replication{}, fmt.Errorf("replication is empty")
	}
	var raw map[string]interface{}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(s, "'", "\"")), &raw); err != nil {
		return replication{}, fmt.Errorf("parse replication: %w", err)
	}
	result := replication{rf: map[string]int{}}
	for key, val := range raw {
		if key == "class" {
			class, ok := val.(string)
			if !ok || strings.TrimSpace(class) == "" {
				return replication{}, fmt.Errorf("replication class must be a non-empty string")
			}
			if idx := strings.LastIndex(class, "."); idx >= 0 {
				class = class[idx+1:]
			}
			result.class = class
			continue
		}
		var n int
		switch v := val.(type) {
		case string:
			parsed, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return replication{}, fmt.Errorf("invalid replication factor for %q", key)
			}
			n = parsed
		case float64:
			if v < 1 || v != float64(int(v)) {
				return replication{}, fmt.Errorf("invalid replication factor for %q", key)
			}
			n = int(v)
		default:
			return replication{}, fmt.Errorf("invalid replication factor for %q", key)
		}
		if n < 1 {
			return replication{}, fmt.Errorf("replication factor for %q must be >= 1", key)
		}
		result.rf[key] = n
	}
	if result.class == "" {
		return replication{}, fmt.Errorf("replication class is required")
	}
	if len(result.rf) == 0 {
		return replication{}, fmt.Errorf("replication factor is required")
	}
	return result, nil
}

func (r replication) format() string {
	keys := make([]string, 0, len(r.rf))
	for key := range r.rf {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := []string{fmt.Sprintf("'class': '%s'", r.class)}
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("'%s': '%d'", key, r.rf[key]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// ValidateReplicationAgainstDefault rejects malformed and below-default
// replication settings, returning canonical CQL on success.
func ValidateReplicationAgainstDefault(requestedRaw, defaultRaw string) (string, error) {
	requested, err := parseReplication(requestedRaw)
	if err != nil {
		return "", fmt.Errorf("invalid requested replication: %w", err)
	}
	defaults, err := parseReplication(defaultRaw)
	if err != nil {
		return "", fmt.Errorf("invalid default replication topology: %w", err)
	}
	switch requested.class {
	case simpleStrategy:
		reqRF, ok := requested.rf[replicationFactorKey]
		if !ok {
			return "", fmt.Errorf("SimpleStrategy requires replication_factor")
		}
		switch defaults.class {
		case simpleStrategy:
			defaultRF, ok := defaults.rf[replicationFactorKey]
			if !ok {
				return "", fmt.Errorf("default SimpleStrategy requires replication_factor")
			}
			if reqRF < defaultRF {
				return "", fmt.Errorf("requested SimpleStrategy RF %d is lower than default RF %d", reqRF, defaultRF)
			}
		case networkStrategy:
			return "", fmt.Errorf("SimpleStrategy cannot be used when default replication is NetworkTopologyStrategy")
		default:
			return "", fmt.Errorf("unsupported default replication class %q", defaults.class)
		}
	case networkStrategy:
		switch defaults.class {
		case networkStrategy:
			for dc, defaultRF := range defaults.rf {
				reqRF, ok := requested.rf[dc]
				if !ok {
					return "", fmt.Errorf("requested replication is missing data center %q", dc)
				}
				if reqRF < defaultRF {
					return "", fmt.Errorf("requested RF %d for data center %q is lower than default RF %d", reqRF, dc, defaultRF)
				}
			}
		case simpleStrategy:
			defaultRF, ok := defaults.rf[replicationFactorKey]
			if !ok {
				return "", fmt.Errorf("default SimpleStrategy requires replication_factor")
			}
			for dc, reqRF := range requested.rf {
				if reqRF < defaultRF {
					return "", fmt.Errorf("requested RF %d for data center %q is lower than default RF %d", reqRF, dc, defaultRF)
				}
			}
		default:
			return "", fmt.Errorf("unsupported default replication class %q", defaults.class)
		}
	default:
		return "", fmt.Errorf("unsupported replication class %q", requested.class)
	}
	return requested.format(), nil
}
