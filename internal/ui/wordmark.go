package ui

// Wordmark selects a complete README banner in single-cell Braille. It
// inherits the terminal foreground, including in light and no-color themes.
// An empty result leaves the caller free to use the compact text header.
func Wordmark(cols, rows int) []string {
	for _, mark := range wordmarks {
		if len(mark) <= rows && maxRunes(mark) <= cols {
			return append([]string(nil), mark...)
		}
	}
	return nil
}

// Largest first. Generated offline from docs/assets/axis-banner-dark.png:
// chafa -f symbols -c none --fg 888888 --bg 000000 --size WxH --stretch
// --symbols braille (replace blank cells with spaces, trim right padding).
var wordmarks = [][]string{
	{
		"         ⢀⣀⣀⣀⣀⣀⣀",
		"     ⢀⣤⡶⠛⢫⡿⠋⣿⠏⠉⠙⠛⠷⣦⣄",
		"   ⢀⣴⠟⠁ ⣴⠏  ⣿⠄     ⠙⢷⣄",
		"  ⣰⡟⠛⠛⠛⣿⠟⠛⠋⠉⣿⠁   ⣀⣴⢾⡟⠹⣧",
		" ⢠⡟   ⢸⡏    ⣹⠁⣠⣴⢿⡏⠁⢸⡇ ⢹⣇    ⢠⣶⣦   ⠰⣶⣄ ⢀⣴⡖ ⢰⡆ ⣠⣶⠶⢶⣦⠄",
		" ⣸⣇⣀⣀⣀⣾⣇⣀⣀⣀⣤⣿⣟⣉⣀⣸⣇⣀⣼⣇⣠⣤⣿   ⢠⣿⠃⢻⣧   ⠈⢻⣦⣿⠋  ⢸⡇ ⢿⣧⣄⣀⡀",
		" ⢹⡏⠉⠉⠉⢻⣇⣤⡿⠟⠉⠙⠛⠷⣤⢸⡇ ⢸⣧⡶⠛⣿  ⢀⣾⣷⣶⣶⣿⣇  ⢀⣾⠟⢿⣄  ⢸⡇ ⢀⠈⠉⠛⢿⡆",
		" ⠸⣧ ⢀⣤⡾⣿⠉      ⠙⣿⡇ ⢸⡿⠁⢰⡟  ⠾⠏    ⠿⠆⠰⠿⠃ ⠈⠻⠧ ⠸⠇ ⠛⠷⠶⠶⠿⠁",
		"  ⠹⣿⣿⣥⣤⣿⣦⣤⣤⣤⣤  ⢠⣽⣧⣤⣼⣧⣤⡟⠁",
		"   ⠘⢷⣄  ⠻⣦  ⣿      ⣠⡼⠋",
		"     ⠉⠻⢶⣤⣈⡳⣄⣻ ⢀⣀⣠⣴⠞⠋",
		"         ⠉⠉⠛⠛⠛⠉⠉⠁",
	},
	{
		"      ⢀⣀⣠⣤⣤⣤⣀⣀",
		"   ⢀⣤⠾⠋⣩⠞⠁⡏ ⠈⠉⠻⢦⣄",
		"  ⣠⠿⠥⠤⣼⠧⠤⠤⡇    ⣠⡽⢧⡀",
		" ⢰⠏  ⣸⠇   ⡇ ⣠⣴⠟⠙⡇⠈⣷    ⣠⣤  ⠠⣤⡀ ⢀⣤⠄⣤⡄⢀⣤⣤⣤⣀",
		" ⣿⣀⣀⣀⣿⣀⣀⣀⣠⣷⣛⣁⣸⣀⣨⣇⣀⣸⡇  ⣰⡟⢻⣆  ⠈⢿⣴⡟⠁ ⣿⡇⢸⣧⣀⣈⠁",
		" ⣿⠉⠁⠈⣿⣠⡿⠛⠉⠙⠳⣦⢸⠄⠈⣧⡞⢻⡇ ⢰⡿⠶⠶⢿⣆ ⢀⣾⠛⣷⡀ ⣿⡇⢀⡈⠉⢙⣷",
		" ⠹⣆⣠⠶⢻⡇     ⠘⣿⡀⢀⡟ ⡾⠁ ⠛    ⠛⠐⠛⠁ ⠈⠛ ⠛⠃⠉⠛⠛⠛⠁",
		"  ⠹⣿⡛⠛⢻⡟⠛⠛⡇ ⠘⠛⠛⠛⢻⡿⠁",
		"   ⠈⠳⢦⣀⡙⢦⡀⡇  ⣀⣤⠾⠋",
		"      ⠈⠉⠛⠛⠛⠛⠋⠉",
	},
	{
		"    ⢀⣀⣤⣤⡤⢤⣄⣀",
		"  ⢠⠴⠋⣡⠎ ⡇  ⠉⠓⢦⡀",
		" ⣰⠋⠉⢹⠏⠉⠉⡇ ⢀⡤⢞⡏⢳⡀   ⣀  ⢀⡀  ⣀⢀⡀ ⢀⣀",
		" ⣏⣀⣀⣿⣀⣀⣀⣷⣚⣉⣇⣨⣇⣀⣇  ⣼⠻⣆ ⠈⠻⣦⡾⠁⢸⡇⢸⣏⣉⠉",
		" ⡇⠁ ⣿⡴⠛⠉⠉⠳⣄⡇⠈⣷⠋⡏ ⣰⠿⠶⠿⣆ ⣴⠛⢷⡀⢸⡇⢠⣈⣉⣿",
		" ⠹⣴⣚⣹⣆⣀⣀⡀ ⣸⣇⣠⣇⡸⠃ ⠉   ⠉⠈⠁  ⠉⠈⠁ ⠉⠉⠁",
		"  ⠘⢦⣀⠙⢆ ⡇  ⢀⣠⠞⠁",
		"    ⠈⠙⠒⠓⠓⠒⠚⠉",
	},
	{
		"   ⢀⣠⢤⢤⠤⢤⣀",
		" ⢀⣴⣉⣰⣃⣸  ⠈⢙⣆",
		" ⡎ ⢰⠃ ⢸⢀⡤⡞⢹⠈⣇  ⢠⣄ ⠠⣄ ⡤⢀⡄⢠⠤⢤",
		"⢸⡓⠒⢺⢒⡶⠾⢿⡒⡗⢺⣲⢾ ⢠⣏⣹⡄ ⢸⢾⡁ ⡇⠙⠶⢤",
		"⠈⢇⡠⠾⡍   ⢹⡇⢸⠃⡞ ⠋  ⠙⠐⠋ ⠓ ⠃⠘⠒⠚",
		" ⠈⠯⡉⠹⡉⢹ ⠈⠉⣩⠟",
		"   ⠈⠑⠊⠾⠄⠒⠊",
	},
}
