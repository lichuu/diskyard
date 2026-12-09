package history

import (
	"fmt"
	"math"
)

// BytesText writes a number of bytes in powers of ten, as the page does:
// "12.3 MB", "950 kB", "4.1 TB".
func BytesText(n float64) string {
	units := []string{"B", "kB", "MB", "GB", "TB", "PB"}
	i := 0
	for math.Abs(n) >= 1000 && i < len(units)-1 {
		n /= 1000
		i++
	}
	if math.Abs(n) >= 100 || i == 0 {
		return fmt.Sprintf("%.0f %s", n, units[i])
	}
	return fmt.Sprintf("%.1f %s", n, units[i])
}

// DurationText says roughly how long a number of days is, for "full in
// about ...": "9 days", "3 weeks", "5 months", "2 years".
func DurationText(days float64) string {
	plural := func(n int, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	switch {
	case days < 14:
		return plural(int(math.Max(1, math.Round(days))), "day")
	case days < 60:
		return plural(int(math.Round(days/7)), "week")
	case days < 730:
		return plural(int(math.Round(days/30.4)), "month")
	}
	return plural(int(math.Round(days/365)), "year")
}
