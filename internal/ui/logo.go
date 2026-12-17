package ui

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// The peak and inset diamond use two vertical pixels per terminal cell.
// Keep the wordmark within the 44-column medium splash, with no trailing pad.
var axisLogo = []string{
	`    ▄██▄      ██▄    ▄██  ██  ▄████████`,
	`   ▄█▀▀█▄      ▀██▄▄██▀   ██  ██`,
	`  ▄█▀  ▀█▄       ████     ██  ▀███████▄`,
	` ▄█▀ ▄▄ ▀█▄    ▄██▀▀██▄   ██         ██`,
	`██▀ ▀██▀ ▀██  ██▀    ▀██  ██  ████████▀`,
}

// Ice blue to lavender, keeping the right edge legible on dark backgrounds.
const (
	logoStartR, logoStartG, logoStartB = 47.0, 239.0, 229.0
	logoEndR, logoEndG, logoEndB       = 186.0, 130.0, 255.0
)

// asciiLogo is the 5-row '#' fallback for terminals that cannot render the
// block and box-drawing glyphs (LC_ALL=C, Linux console). Letters A X I S are
// joined by one space.
var asciiLogo = []string{
	` ###  #   # #####  ####`,
	`#   #  # #    #   #    `,
	`#####   #     #    ### `,
	`#   #  # #    #       #`,
	`#   # #   # ##### #### `,
}

// maxRunes returns the widest row, in runes. Gradient columns are mapped
// against this so every row shares the same horizontal color position.
func maxRunes(rows []string) int {
	w := 0
	for _, l := range rows {
		if r := len([]rune(l)); r > w {
			w = r
		}
	}
	return w
}

// LogoWidth is the display width of the Unicode logo.
func LogoWidth() int { return maxRunes(axisLogo) }

// ASCIILogoWidth is the display width of the ASCII logo.
func ASCIILogoWidth() int { return maxRunes(asciiLogo) }

// LogoLines returns the Unicode logo rows painted at depth d. ColorNone yields
// the plain rows; otherwise every row ends with a reset so a caller can place
// rows anywhere without color bleeding into neighboring text.
func LogoLines(d ColorDepth) []string { return paintLogo(axisLogo, d) }

// ASCIILogoLines returns the plain 5-row '#' logo. It is unpainted; callers
// that want a gradient apply it themselves per depth.
func ASCIILogoLines() []string { return append([]string(nil), asciiLogo...) }

// paintLogo applies the diagonal gradient (t = 0.75*col + 0.25*row),
// emitting color through FgRGB so it degrades per depth. Spaces
// and '_' stay uncolored so letterforms pop against the background.
func paintLogo(rows []string, d ColorDepth) []string {
	out := make([]string, len(rows))
	if d == ColorNone {
		copy(out, rows)
		return out
	}
	width := maxRunes(rows)
	for row, line := range rows {
		var sb strings.Builder
		rowFrac := float64(row) / float64(max(len(rows)-1, 1))
		for col, ch := range []rune(line) {
			if ch == ' ' || ch == '_' {
				sb.WriteRune(ch)
				continue
			}
			colFrac := float64(col) / float64(max(width-1, 1))
			t := 0.75*colFrac + 0.25*rowFrac
			if t > 1 {
				t = 1
			}
			r := logoStartR + t*(logoEndR-logoStartR)
			g := logoStartG + t*(logoEndG-logoStartG)
			b := logoStartB + t*(logoEndB-logoStartB)
			sb.WriteString(FgRGB(uint8(r), uint8(g), uint8(b), d))
			sb.WriteRune(ch)
		}
		sb.WriteString("\033[0m")
		out[row] = sb.String()
	}
	return out
}

// PrintLogo prints the AXIS logo followed by a centered version label. Color
// depth and glyph set follow the environment: the gradient degrades to 256 or
// 16 colors, and terminals without Unicode get the ASCII logo. When color is
// disabled the letterforms are printed plainly.
func PrintLogo(w io.Writer, version string) {
	depth := ColorNone
	if Enabled() {
		depth = DetectColorDepth(os.Getenv)
	}
	rows, compact := axisLogo, "▲ AXIS"
	unicode := UnicodeSupported(os.Getenv)
	if !unicode {
		rows, compact = asciiLogo, "^ AXIS"
	}
	// The version command buffers its output, so its writer has no fd.
	terminal := os.Stdout
	if f, ok := w.(*os.File); ok {
		terminal = f
	}
	if cols, height, err := termGetSize(int(terminal.Fd())); err == nil && cols > 0 {
		// Leave space for build and daemon details below the banner.
		if unicode && height >= 19 {
			if mark := Wordmark(cols, min(8, height-12)); len(mark) > 0 {
				rows = mark
				depth = ColorNone // inherit the foreground, even on a light terminal
			}
		}
		if cols < maxRunes(rows) {
			rows = []string{compact}
		}
	}
	width := maxRunes(rows)

	for _, line := range paintLogo(rows, depth) {
		if depth == ColorNone {
			fmt.Fprintln(w, strings.TrimRight(line, " "))
		} else {
			fmt.Fprintln(w, line)
		}
	}

	// Centered version label beneath the logo.
	plain := "v" + version
	pad := max((width-len([]rune(plain)))/2, 0)
	if Enabled() {
		fmt.Fprintf(w, "%s%s\n", strings.Repeat(" ", pad), Dim(plain))
	} else {
		fmt.Fprintf(w, "%s%s\n", strings.Repeat(" ", pad), plain)
	}
}
