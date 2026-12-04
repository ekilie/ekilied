package daemon

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// jobParamKeyList returns the sorted key names for a job params map. It never
// includes values, because job params can carry raw .env content, git tokens
// and worker environment maps.
func jobParamKeyList(params map[string]any) string {
	return fmt.Sprintf("keys=[%s]", strings.Join(sortedMapKeys(params), " "))
}

// resultKeyList returns only the shape of a job result. A result can include
// read_env content, so values must never reach the log.
func resultKeyList(result any) string {
	if result == nil {
		return "result=none"
	}

	switch value := result.(type) {
	case map[string]any:
		return fmt.Sprintf("result_keys=[%s]", strings.Join(sortedMapKeys(value), " "))
	case map[string]string:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		return fmt.Sprintf("result_keys=[%s]", strings.Join(keys, " "))
	}

	encoded, err := json.Marshal(result)
	if err != nil {
		return "result=unavailable"
	}
	return fmt.Sprintf("result_type=%T result_bytes=%d", result, len(encoded))
}

func sortedMapKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
