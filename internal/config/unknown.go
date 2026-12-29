package config

import (
	"reflect"
	"strings"

	"github.com/BurntSushi/toml"
)

// unknownKey is a key in the user's file that no setting reads.
type unknownKey struct {
	key   string
	near  string // the setting it looks like, "" when none does
	guard bool   // it could let a critical PR merge outside its windows
}

func (u unknownKey) String() string {
	s := u.key + ": unknown key"
	if u.near != "" {
		s += " (did you mean " + u.near + "?)"
	}
	return s
}

// guardsMerges reports whether a setting decides which PRs wait for a merge
// window, or when: a typo there would let a critical PR merge at any time. The
// settings that only pick those PRs count when windows are set, since without
// windows none waits.
func guardsMerges(key string, windows bool) bool {
	switch key {
	case "production_label", "production_label_is_critical", "envs":
		return windows
	}
	return key == "merge_windows" || strings.HasPrefix(key, "merge_windows.")
}

// unknownKeys lists the keys toml.Decode found no setting for. An unknown
// table is listed once, without its keys. windows is whether the file sets
// merge windows.
func unknownKeys(md toml.MetaData, windows bool) []unknownKey {
	known := knownKeys(reflect.TypeOf(Config{}), "")
	var out []unknownKey
	seen := map[string]bool{}
	for _, k := range md.Undecoded() {
		if seen[k.String()] {
			continue // each table of an array repeats its keys
		}
		seen[k.String()] = true
		low := strings.ToLower(k.String()) // toml matches settings in any case
		u := unknownKey{key: k.String(), near: nearest(low, known)}
		u.guard = guardsMerges(low, windows) || guardsMerges(u.near, windows)
		if n := len(out) - 1; n >= 0 && strings.HasPrefix(u.key, out[n].key+".") {
			// [windows] resembles no table, but the days in it give it away.
			if u.guard && !out[n].guard {
				out[n].guard, out[n].near = true, u.near
				if table, _ := splitLeaf(u.near); table != "" {
					out[n].near = table
				}
			}
			continue
		}
		out = append(out, u)
	}
	return out
}

// knownKeys lists the dotted name of every setting and table in t.
func knownKeys(t reflect.Type, prefix string) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := f.Tag.Get("toml")
		if name == "" {
			continue
		}
		out = append(out, prefix+name)
		if f.Type.Kind() == reflect.Struct {
			out = append(out, knownKeys(f.Type, prefix+name+".")...)
		}
	}
	return out
}

// nearest returns the known key that key most likely misspells or misplaces,
// "" when none is close or several are equally close.
func nearest(key string, known []string) string {
	table, leaf := splitLeaf(key)
	best, bestDist := "", -1
	for _, k := range known {
		t, l := splitLeaf(k)
		d := distance(leaf, l)
		if d > len(leaf)/3 {
			continue
		}
		if t != table {
			d += min(distance(table, t), 3)
		}
		switch {
		case bestDist < 0 || d < bestDist:
			best, bestDist = k, d
		case d == bestDist:
			best = ""
		}
	}
	return best
}

func splitLeaf(key string) (table, leaf string) {
	if i := strings.LastIndexByte(key, '.'); i >= 0 {
		return key[:i], key[i+1:]
	}
	return "", key
}

// distance is the Levenshtein distance between a and b.
func distance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= len(a); i++ {
		diag := row[0]
		row[0] = i
		for j := 1; j <= len(b); j++ {
			cost := diag
			if a[i-1] != b[j-1] {
				cost++
			}
			diag = row[j]
			row[j] = min(cost, row[j]+1, row[j-1]+1)
		}
	}
	return row[len(b)]
}
