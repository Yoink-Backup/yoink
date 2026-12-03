package api

import (
	"strconv"
)

// ByteSize is a size in the console's words: "993 kB", "1.2 GB", one decimal below 10 of a unit, none above. The unit is
// chosen after rounding, so 999 950 bytes are "1.0 MB", not "1000 kB".
func ByteSize(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10) + " bytes"
	}
	units := []string{"kB", "MB", "GB", "TB", "PB"}
	value, i := float64(n)/1000, 0
	shown := func() string {
		digits := 0
		if value < 9.95 {
			digits = 1
		}
		return strconv.FormatFloat(value, 'f', digits, 64)
	}
	for i < len(units)-1 {
		if rounded, _ := strconv.ParseFloat(shown(), 64); rounded < 1000 {
			break
		}
		value, i = value/1000, i+1
	}
	return shown() + " " + units[i]
}
