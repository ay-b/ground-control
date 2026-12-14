package agent

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// screen reads what a program drew on a terminal. Claude's prompts move the cursor instead of writing spaces and draw
// over earlier lines, so the bytes alone do not say what is shown.
func screen(raw []byte) string {
	var lines [][]rune
	row, col := 0, 0
	put := func(r rune) {
		for len(lines) <= row {
			lines = append(lines, nil)
		}
		for len(lines[row]) <= col {
			lines[row] = append(lines[row], ' ')
		}
		lines[row][col] = r
		col++
	}
	for i := 0; i < len(raw); {
		switch c := raw[i]; {
		case c == 0x1b && i+1 < len(raw) && raw[i+1] == '[':
			j := i + 2
			for j < len(raw) && (raw[j] < 0x40 || raw[j] > 0x7e) {
				j++
			}
			if j == len(raw) {
				return join(lines)
			}
			args := strings.Split(string(raw[i+2:j]), ";")
			arg := func(k, otherwise int) int {
				if k < len(args) {
					if n, err := strconv.Atoi(args[k]); err == nil && n > 0 {
						return min(n, 10000)
					}
				}
				return otherwise
			}
			switch raw[j] {
			case 'A':
				row = max(row-arg(0, 1), 0)
			case 'B':
				row += arg(0, 1)
			case 'C':
				col += arg(0, 1)
			case 'D':
				col = max(col-arg(0, 1), 0)
			case 'E':
				row, col = row+arg(0, 1), 0
			case 'F':
				row, col = max(row-arg(0, 1), 0), 0
			case 'G':
				col = arg(0, 1) - 1
			case 'H', 'f':
				row, col = arg(0, 1)-1, arg(1, 1)-1
			case 'J':
				switch string(raw[i+2 : j]) {
				case "2", "3":
					lines = nil
				case "", "0":
					if row < len(lines) {
						lines[row] = lines[row][:min(col, len(lines[row]))]
						lines = lines[:row+1]
					}
				}
			case 'K':
				if row < len(lines) {
					switch string(raw[i+2 : j]) {
					case "2":
						lines[row] = nil
					case "", "0":
						lines[row] = lines[row][:min(col, len(lines[row]))]
					}
				}
			}
			i = j + 1
		case c == 0x1b && i+1 < len(raw) && raw[i+1] == ']': // a title or a link: ends at BEL or ESC \
			j := i + 2
			for j < len(raw) && raw[j] != 0x07 && raw[j] != 0x1b {
				j++
			}
			if j < len(raw) && raw[j] == 0x1b {
				j++
			}
			i = j + 1
		case c == 0x1b:
			i += 2
			if i-1 < len(raw) && (raw[i-1] == '(' || raw[i-1] == ')') {
				i++
			}
		case c == '\r':
			col = 0
			i++
		case c == '\n':
			row++
			i++
		case c < 0x20:
			i++
		default:
			r, size := utf8.DecodeRune(raw[i:])
			put(r)
			i += size
		}
	}
	return join(lines)
}

func join(lines [][]rune) string {
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(strings.TrimRight(string(line), " "))
		b.WriteByte('\n')
	}
	return b.String()
}
