// Package artifacts lets agents put files into an S3 store through the main service. The agent holds no S3 credential: it
// sends the file to the hub, which stores it, keeps a row of it and hands back a time-limited link.
package artifacts

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// MinTTL and MaxTTL bound how long a class may keep its files.
	MinTTL = time.Hour
	MaxTTL = 10 * 365 * 24 * time.Hour
	// MaxClassFile is the largest class file an agent may report.
	MaxClassFile = 8 << 10
)

var (
	className = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	ttlText   = regexp.MustCompile(`^([0-9]+)([dhw])$`)
)

// Class is what one line of the class file says: how long the files live, and whether the class shows in Docs.
type Class struct {
	TTL  time.Duration
	Site bool
}

// SiteMarker is the word that puts a class on the Docs site. Alone it means the longest life, 10 years.
const SiteMarker = "site"

// ParseClasses reads the class file for the lifetimes only.
func ParseClasses(text string) (map[string]time.Duration, error) {
	specs, err := ParseClassSpecs(text)
	if err != nil {
		return nil, err
	}
	out := make(map[string]time.Duration, len(specs))
	for n, c := range specs {
		out[n] = c.TTL
	}
	return out, nil
}

// ParseClassSpecs reads the class file, a small subset of yml:
//
//	classes:
//	  documents: 365d   # d days, h hours, w weeks
//	  builds: 1d
//	  reports: site     # on the Docs site, kept 10 years
//	  manuals: 3650d site
//
// Comments (#) and blank lines are ignored. Every error names its line. A file with no marker reads as it always did.
func ParseClassSpecs(text string) (map[string]Class, error) {
	out := map[string]Class{}
	seenHead := false
	for i, raw := range strings.Split(text, "\n") {
		n := i + 1
		line := raw
		if j := strings.Index(line, "#"); j >= 0 {
			line = line[:j]
		}
		line = strings.TrimRight(line, " \t\r")
		if line == "" {
			continue
		}
		indented := line[0] == ' ' || line[0] == '\t'
		if !seenHead {
			if indented || line != "classes:" {
				return nil, fmt.Errorf("line %d: the file starts with the line \"classes:\"", n)
			}
			seenHead = true
			continue
		}
		if !indented {
			return nil, fmt.Errorf("line %d: only indented name: lifetime lines are allowed under \"classes:\"", n)
		}
		name, value, found := strings.Cut(strings.TrimSpace(line), ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !found {
			return nil, fmt.Errorf("line %d: expected name: lifetime, such as documents: 365d", n)
		}
		if !className.MatchString(name) {
			return nil, fmt.Errorf("line %d: the class name %q must be 1 to 32 characters of a-z, 0-9 and -", n, name)
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("line %d: the class %q is given twice", n, name)
		}
		c, err := parseSpec(value)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		out[name] = c
	}
	if !seenHead {
		return nil, fmt.Errorf("line 1: the file starts with the line \"classes:\"")
	}
	return out, nil
}

// parseSpec reads "365d", "site" or "365d site" (the two words in either order).
func parseSpec(v string) (Class, error) {
	var c Class
	ttlWord := ""
	for _, w := range strings.Fields(v) {
		switch {
		case w == SiteMarker && !c.Site:
			c.Site = true
		case ttlWord == "":
			ttlWord = w
		default:
			return Class{}, fmt.Errorf("the lifetime %q may be a lifetime and the word %q, nothing more", v, SiteMarker)
		}
	}
	switch {
	case ttlWord != "":
		ttl, err := parseTTL(ttlWord)
		if err != nil {
			return Class{}, err
		}
		c.TTL = ttl
	case c.Site:
		c.TTL = MaxTTL
	default:
		_, err := parseTTL(v)
		return Class{}, err
	}
	return c, nil
}

func parseTTL(v string) (time.Duration, error) {
	m := ttlText.FindStringSubmatch(v)
	if m == nil {
		return 0, fmt.Errorf("the lifetime %q is a number and a unit d, h or w, such as 365d", v)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n > 100000 {
		return 0, fmt.Errorf("the lifetime %q is too long: at most 10 years", v)
	}
	unit := map[string]time.Duration{"h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}[m[2]]
	d := time.Duration(n) * unit
	if d < MinTTL {
		return 0, fmt.Errorf("the lifetime %q is too short: at least 1h", v)
	}
	if d > MaxTTL {
		return 0, fmt.Errorf("the lifetime %q is too long: at most 10 years", v)
	}
	return d, nil
}
