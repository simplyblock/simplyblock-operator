// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/simplyblock/atlas/ptr"
)

var exponentMultipliers = []string{"", "K", "M", "G", "T", "P", "E", "Z"}
var uuidRegex = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-5][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)

func ContainsString(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}

func RemoveString(slice []string, s string) []string {
	newSlice := []string{}
	for _, v := range slice {
		if v != s {
			newSlice = append(newSlice, v)
		}
	}
	return newSlice
}

func JoinList(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return strings.Join(list, ",")
}

func parseUnit(unit string, mode string, strict bool) (int, int, error) {
	unit = strings.TrimSpace(unit)

	regexes := map[string]string{
		"si/iec": `^((?P<prefix>[kKMGTPEZ])(?P<binary>i)?)?` + ternary(strict, `B$`, `B?$`),
		"jedec":  `^(?P<prefix>[KMGTPEZ])?` + ternary(strict, `B$`, `B?$`),
	}

	regex, ok := regexes[mode]
	if !ok {
		return 0, 0, fmt.Errorf("invalid mode: %s", mode)
	}

	re := regexp.MustCompile(regex)
	m := re.FindStringSubmatch(unit)
	if m == nil {
		return 0, 0, errors.New("invalid unit")
	}

	prefix := ""
	binary := false

	for i, name := range re.SubexpNames() {
		if name == "prefix" && m[i] != "" {
			prefix = m[i]
		}
		if name == "binary" && m[i] != "" {
			binary = true
		}
	}

	if mode == "jedec" {
		binary = true
	}

	prefix = strings.ToUpper(prefix)

	if strict {
		if (binary && prefix == "K") || (!binary && prefix == "K") {
			return 0, 0, errors.New("invalid K prefix in strict mode")
		}
	}

	expIndex := -1
	for i, p := range exponentMultipliers {
		if p == prefix {
			expIndex = i
			break
		}
	}

	if expIndex < 0 {
		return 0, 0, errors.New("invalid prefix")
	}

	base := 10
	exp := expIndex * 3

	if binary {
		base = 2
		exp = expIndex * 10
	}

	return base, exp, nil
}

func ParseSize(input string, mode string, assumeUnit string, strict bool) *int64 {
	input = strings.TrimSpace(input)

	if n, err := strconv.ParseInt(input, 10, 64); err == nil {
		if assumeUnit == "" {
			return ptr.To(n)
		}
		base, exp, err := parseUnit(assumeUnit, mode, strict)
		if err != nil {
			return nil
		}
		return scaled(n, base, exp)
	}

	re := regexp.MustCompile(`^(?P<size>[0-9]+)\s*(?P<unit>\w+)?$`)
	m := re.FindStringSubmatch(input)
	if m == nil {
		return nil
	}

	sizeVal, err := strconv.ParseInt(m[re.SubexpIndex("size")], 10, 64)
	if err != nil {
		// More digits than an int64 holds.
		return nil
	}
	unit := m[re.SubexpIndex("unit")]
	if unit == "" {
		unit = assumeUnit
	}

	base, exp, err := parseUnit(unit, mode, strict)
	if err != nil {
		return nil
	}

	return scaled(sizeVal, base, exp)
}

// scaled is n × base^exp, or nil when that does not fit an int64. A product that
// wrapped would be a size nobody wrote: 137438953472G reads as about 8 EB.
func scaled(n int64, base, exp int) *int64 {
	unit := int64(1)
	for i := 0; i < exp; i++ {
		if unit > math.MaxInt64/int64(base) {
			return nil
		}
		unit *= int64(base)
	}
	if n > math.MaxInt64/unit || n < math.MinInt64/unit {
		return nil
	}
	return ptr.To(n * unit)
}

// ParseHugePagesSize reads a minHugePagesSize as bytes. A bare number is
// gigabytes, as the field documents; a unit is decimal (16G is 16 × 10⁹) unless
// it says binary (16Gi is 16 × 2³⁰).
//
// It returns an error rather than ParseSize's nil, because every caller either
// refuses the value or sends it: a nil that became "unset" on the way to the
// control plane would have the node size itself and nothing say the stated
// floor was dropped.
func ParseHugePagesSize(raw string) (int64, error) {
	size := ParseSize(raw, "si/iec", "G", false)
	if size == nil || *size <= 0 {
		return 0, fmt.Errorf("minHugePagesSize is %q, which is not a size. Write a number of "+
			"gigabytes, optionally with a decimal or binary unit such as 16G or 16Gi", raw)
	}
	return *size, nil
}

func ternary(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

func HumanBytes(size int64, mode string) string {
	if size <= 0 {
		return "0 B"
	}

	var base float64
	switch mode {
	case "si":
		base = 1000
	default: // "iec"
		base = 1024
	}

	exp := int(math.Log(float64(size)) / math.Log(base))
	if exp >= len(exponentMultipliers) {
		exp = len(exponentMultipliers) - 1
	}

	sizeInUnit := float64(size) / math.Pow(base, float64(exp))
	prefix := exponentMultipliers[exp]

	if mode == "iec" && prefix != "" {
		prefix += "i"
	}

	return fmt.Sprintf("%.1f %sB", sizeInUnit, prefix)
}

func IsUUID(s string) bool {
	return uuidRegex.MatchString(s)
}

// ShellQuote wraps s in single quotes for use in a sourced shell env file.
// Any single quotes within s are escaped using the '\” idiom so the value
// is safe regardless of spaces or special characters.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// ClusterActivated reports whether a status of the control plane is one only
// an activation brings a cluster to: active, degraded, read_only, and the
// in_expansion and in_shrink a node add or removal holds an activated cluster
// at (sbcli Cluster.STATUS_*).
//
// It is what an Activate operation skips its call on and what it completes on,
// so that the two agree on when an activation is done, and what a deployment
// document asks for no activation on. The control plane refuses an Activate
// only on an active cluster, without force (cluster_ops._cluster_activate),
// and runs the re-activation on every other status, so this list rather than
// the control plane is what keeps a serving cluster from being activated
// again. Suspended and unready are the statuses an activation starts from, and
// in_activation is an attempt running.
func ClusterActivated(status string) bool {
	switch status {
	case ClusterStatusActive, ClusterStatusDegraded, ClusterStatusReadOnly,
		ClusterStatusInExpansion, ClusterStatusInShrink:
		return true
	}
	return false
}
