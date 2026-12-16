package jobengine

import (
	"fmt"
	"strings"

	"github.com/ekilie/ekilied/internals/dnsrepair"
)

func validateDNSRepairAction(params map[string]any) error {
	if value, ok := params["force"]; ok {
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("force must be a boolean")
		}
	}
	for _, host := range stringSliceParam(params["check_hosts"]) {
		if err := validateDomain(strings.ToLower(host)); err != nil {
			return err
		}
	}
	return nil
}

func runDNSRepairAction(ac *ActionContext) (any, error) {
	force, _ := ac.Params["force"].(bool)
	hosts := stringSliceParam(ac.Params["check_hosts"])
	if len(hosts) == 0 {
		hosts = []string{"github.com"}
	}
	ac.Logf("[dns] checking resolution for %s...", strings.Join(hosts, ", "))
	result, err := dnsrepair.Repair(ac.Ctx, force, hosts)
	if err != nil {
		ac.Logf("[dns] repair failed: %v", err)
		// Preserve the partial result on failure, matching the previous
		// inline switch behaviour.
		return result, err
	}
	ac.Logf("[dns] healthy=%t applied=%t resolvers=%s latency=%dms",
		result.Health.OK, result.Applied,
		strings.Join(result.Health.Resolvers, " "), result.Health.LatencyMS)
	return result, nil
}
