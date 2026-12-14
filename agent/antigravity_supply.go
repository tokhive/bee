package bee

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// antigravitySupply is what a Google sign-in did to the supply configuration.
type antigravitySupply int

const (
	// antigravityNotSupplied: there is no supply configuration yet, and bee
	// start or bee setup offers the account with the others when it writes
	// one; or the sign-in left the configuration alone.
	antigravityNotSupplied antigravitySupply = iota
	// antigravityAdded: the account was added to the configuration.
	antigravityAdded
	// antigravityAlreadySupplied: the configuration already supplied it.
	antigravityAlreadySupplied
)

// addAntigravitySupply adds the Google account to the supply configuration
// bee setup wrote, so a sign-in needs no second pass through setup: it adds
// the antigravity source and its targets and keeps every other setting as it
// was. With no configuration it writes none, so that bee start still offers
// every account found, this one among them. A configuration setup leaves to
// the provider is left to them too.
func addAntigravitySupply(ctx context.Context, path string) (antigravitySupply, error) {
	before, err := configurationSnapshot(path)
	if err != nil {
		return antigravityNotSupplied, err
	}
	if before == nil {
		return antigravityNotSupplied, nil
	}
	existing, err := existingEgress(ctx, path)
	if err != nil {
		return antigravityNotSupplied, err
	}
	if existing.Antigravity != nil {
		return antigravityAlreadySupplied, nil
	}
	// The file is edited field by field, not rebuilt from what Bee reads of
	// it, so that nothing the provider set is lost on the way.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(before, &fields); err != nil {
		return antigravityNotSupplied, err
	}
	var targets []string
	if raw, ok := fields["targets"]; ok {
		if err := json.Unmarshal(raw, &targets); err != nil {
			return antigravityNotSupplied, err
		}
	}
	for _, platform := range platformTargets {
		if platform.field == "antigravity" && !slices.Contains(targets, platform.target) {
			targets = append(targets, platform.target)
		}
	}
	if fields["targets"], err = json.Marshal(targets); err != nil {
		return antigravityNotSupplied, err
	}
	if fields["antigravity"], err = json.Marshal(antigravitySetting{Capabilities: true}); err != nil {
		return antigravityNotSupplied, err
	}
	raw, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return antigravityNotSupplied, err
	}
	cfg, err := decodeEgress(raw)
	if err == nil {
		err = cfg.validate()
	}
	if err != nil {
		return antigravityNotSupplied, err
	}
	current, err := configurationSnapshot(path)
	if err != nil {
		return antigravityNotSupplied, err
	}
	if !bytes.Equal(current, before) {
		return antigravityNotSupplied, fmt.Errorf("%s changed during the sign-in; it was not overwritten", path)
	}
	if err := writePrivateFile(path, append(raw, '\n'), ".egress-*"); err != nil {
		return antigravityNotSupplied, fmt.Errorf("save supply configuration %s: %w", path, err)
	}
	return antigravityAdded, nil
}
