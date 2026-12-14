package haul

import (
	"fmt"
	"regexp"
	"strings"
)

// progressRe is a line of rsync --info=progress2: "  1,234,567  45%  10.00MB/s  0:00:12 (xfr#3, to-chk=10/20)".
var progressRe = regexp.MustCompile(`^\s*([\d,]+)B?\s+(\d+)%\s+(\S+/s)\s+(\d+:\d\d:\d\d)(?:\s+\(xfr#(\d+), to-chk=(\d+)/(\d+)\))?`)

// ProgressNote says a line of rsync --info=progress2 in words for the note of the step; any other line stays as it is.
func ProgressNote(line string) string {
	g := progressRe.FindStringSubmatch(line)
	if g == nil {
		return line
	}
	var n int64
	for _, c := range strings.ReplaceAll(g[1], ",", "") {
		n = n*10 + int64(c-'0')
	}
	s := fmt.Sprintf("copying: %s so far, %s%%, %s, about %s left", byteText(n), g[2], g[3], g[4])
	if g[5] != "" {
		s += fmt.Sprintf(", %s files sent, %s of %s left to check", g[5], g[6], g[7])
	}
	return s
}

func byteText(n int64) string {
	switch {
	case n >= gib:
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(gib))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}
