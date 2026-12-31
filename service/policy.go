package service

import "github.com/rustyeddy/trader"

// The research policy types are the engine's (trader.ResolvePolicy); they are
// named here so a transport can carry them without importing the engine.
type (
	PolicyConfig    = trader.PolicyConfig
	PolicySettings  = trader.PolicySettings
	PolicySelection = trader.PolicySelection
)

// ParsePolicySelection is trader.ParsePolicySelection, for a transport.
func ParsePolicySelection(name string, values map[string]string, disable []string) (PolicySelection, error) {
	return trader.ParsePolicySelection(name, values, disable)
}

// CheckPolicies reports a research policy configuration that no run could be
// resolved from, so a server can refuse it at start.
func CheckPolicies(cfg PolicyConfig) error {
	_, err := trader.ResolvePolicy(cfg, PolicySelection{})
	return err
}
