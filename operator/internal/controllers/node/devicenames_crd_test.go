// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The StorageNode CRD as the API server enforces it: spec.config.deviceNames
// and the deprecated spec.config.pcieAllowList carry no immutability rule,
// because migration and the allow-list fold write them. A CEL rule binds
// the operator as much as a user, so the rule would refuse the migration's
// patch; users are kept out by the StorageNode webhook instead.

package node

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestMigrationCanWriteTheDeviceNames(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "crd", "bases", "storage.simplyblock.io_storagenodes.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]any
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	dig := func(m any, keys ...string) any {
		for _, k := range keys {
			mm, _ := m.(map[string]any)
			m = mm[k]
		}
		return m
	}
	for _, v := range dig(crd, "spec", "versions").([]any) {
		if dig(v, "name") != "v1alpha2" {
			continue
		}
		config := dig(v, "schema", "openAPIV3Schema", "properties", "spec", "properties", "config")
		configRules, _ := dig(config, "x-kubernetes-validations").([]any)
		// deviceNames is written by migration and by the allow-list fold, and
		// the deprecated pcieAllowList is cleared by the fold.
		for _, name := range []string{"deviceNames", "pcieAllowList"} {
			field, _ := dig(config, "properties", name).(map[string]any)
			if field == nil {
				t.Fatalf("the v1alpha2 schema has no spec.config.%s", name)
			}
			if rules, _ := field["x-kubernetes-validations"].([]any); len(rules) > 0 {
				t.Errorf("spec.config.%s carries %v, which refuses the operator's patch", name, rules)
			}
			for _, r := range configRules {
				if rule, _ := r.(map[string]any)["rule"].(string); rule == "!has(oldSelf."+name+") || has(self."+name+")" {
					t.Errorf("spec.config carries %q, the once-set half of the immutability marker", rule)
				}
			}
		}
		return
	}
	t.Fatal("the CRD has no v1alpha2 version")
}

// A StorageNode's deviceNames takes the by-path link a document names a block
// device by, colons and all. The pattern is read off the CRD and compiled as Go
// regexp, which agrees with the API server's ECMA dialect on this expression.
func TestTheDeviceNamesTakeASlotLink(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "crd", "bases", "storage.simplyblock.io_storagenodes.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Name   string `json:"name"`
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									Config struct {
										Properties struct {
											DeviceNames struct {
												Items struct {
													Pattern string `json:"pattern"`
												} `json:"items"`
											} `json:"deviceNames"`
										} `json:"properties"`
									} `json:"config"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	for _, v := range crd.Spec.Versions {
		if v.Name != "v1alpha2" {
			continue
		}
		pattern := regexp.MustCompile(v.Schema.OpenAPIV3Schema.Properties.Spec.Properties.Config.Properties.DeviceNames.Items.Pattern)
		for _, name := range []string{"/dev/disk/by-path/pci-0000:00:08.0", "/dev/sdb", "0000:5e:00.0", "nvme0n1"} {
			if !pattern.MatchString(name) {
				t.Errorf("deviceNames refuses %q under %s", name, pattern)
			}
		}
		return
	}
	t.Fatal("the CRD has no v1alpha2 version")
}
