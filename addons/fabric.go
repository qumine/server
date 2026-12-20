package addons

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// Check direct, hard constraints on the selected Fabric installation. The
// loader handles nested jars, overrides, nonnumeric versions and other mods.
// https://wiki.fabricmc.net/documentation:fabric_mod_json_spec#versionrange
func (s *Syncer) checkFabric(f *zip.File) error {
	if f == nil || f.UncompressedSize64 > 1<<20 {
		return nil
	}
	r, err := f.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	var mod struct {
		Environment string                     `json:"environment"`
		Depends     map[string]json.RawMessage `json:"depends"`
		Breaks      map[string]json.RawMessage `json:"breaks"`
	}
	if json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&mod) != nil || mod.Environment == "client" {
		return nil
	}
	for _, target := range []struct{ key, label, version string }{
		{"fabricloader", "Fabric Loader", s.LoaderVersion}, {"minecraft", "Minecraft", s.GameVersion},
	} {
		if target.version == "" {
			continue
		}
		for _, rule := range []struct {
			ranges   json.RawMessage
			conflict bool
			verb     string
		}{
			{mod.Depends[target.key], false, "requires"}, {mod.Breaks[target.key], true, "is incompatible with"},
		} {
			if len(rule.ranges) == 0 {
				continue
			}
			var ranges []string
			if json.Unmarshal(rule.ranges, &ranges) != nil {
				var one string
				if json.Unmarshal(rule.ranges, &one) != nil {
					continue
				}
				ranges = []string{one}
			}
			if len(ranges) == 0 {
				continue
			}
			// Arrays offer alternatives. An unknown alternative must not
			// turn a possibly compatible mod into a hard refusal.
			matched, unknown := false, false
			for _, expr := range ranges {
				ok, known := matchesRange(target.version, expr)
				matched = matched || ok
				unknown = unknown || !known
			}
			if !unknown && matched == rule.conflict {
				return fmt.Errorf("this Fabric mod %s %s %s, but the selected version is %s", rule.verb, target.label, strings.Join(ranges, " or "), target.version)
			}
		}
	}
	return nil
}

// Fabric treats missing numeric components as zero. Unsupported syntax
// returns known=false, so the real loader gets the final decision.
func matchesRange(version, expr string) (matches, known bool) {
	if len(expr) > 256 || strings.ContainsAny(expr, "|,") || strings.TrimSpace(expr) == "" {
		return false, false
	}
	actual, ok := numericVersion(version)
	if !ok {
		return false, false
	}
	for term := range strings.FieldsSeq(expr) {
		if term == "*" {
			continue
		}
		op := ""
		for _, prefix := range []string{">=", "<=", ">", "<", "=", "~", "^"} {
			if strings.HasPrefix(term, prefix) {
				op = prefix
				term = term[len(prefix):]
				break
			}
		}
		wildcard := false
		for strings.HasSuffix(term, ".x") || strings.HasSuffix(term, ".X") || strings.HasSuffix(term, ".*") {
			wildcard = true
			term = term[:len(term)-2]
		}
		required, ok := numericVersion(term)
		if !ok || wildcard && op != "" && op != "=" {
			return false, false
		}
		n := max(2, len(actual), len(required))
		x := append(slices.Clone(actual), make([]int, n-len(actual))...)
		y := required
		y = append(y, make([]int, n-len(y))...)
		order := slices.Compare(x, y)
		switch {
		case wildcard:
			matches = slices.Equal(x[:len(required)], required)
		case op == ">=":
			matches = order >= 0
		case op == "<=":
			matches = order <= 0
		case op == ">":
			matches = order > 0
		case op == "<":
			matches = order < 0
		case op == "^":
			matches = order >= 0 && x[0] == y[0]
		case op == "~":
			matches = order >= 0 && x[0] == y[0] && x[1] == y[1]
		default:
			matches = order == 0
		}
		if !matches {
			return false, true
		}
	}
	return true, true
}

func numericVersion(v string) ([]int, bool) {
	v, _, _ = strings.Cut(v, "+")
	var out []int
	for part := range strings.SplitSeq(v, ".") {
		n, err := strconv.ParseUint(part, 10, 31)
		if err != nil {
			return nil, false
		}
		out = append(out, int(n))
	}
	return out, true
}
