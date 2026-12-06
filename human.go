package main

// human.go: byte, duration and clock rendering. Binary units (KiB, MiB)
// match what the rest of the tooling world prints; pretending 1000-based
// units would make ydl disagree with every other downloader on screen.

import "fmt"

// humanBytes renders a byte count; sizes below 1 KiB render as bytes.
func humanBytes(n int64) string {
	if n < 0 {
		return "?"
	}
	if n < 1024 {
		return fmt.Sprintf("%dB", n)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	size := float64(n)
	i := -1
	for size >= 1024 && i < len(units)-1 {
		size /= 1024
		i++
	}
	if size >= 100 {
		return fmt.Sprintf("%.0f%s", size, units[i])
	}
	return fmt.Sprintf("%.1f%s", size, units[i])
}

// humanDuration renders a length like 3m42s or 1h02m03s.
func humanDuration(sec int64) string {
	if sec <= 0 {
		return ""
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh%02dm%02ds", h, m, s)
	case m > 0:
		return fmt.Sprintf("%dm%02ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

// humanClock renders an ETA on a clock face: 00:12, 04:05, 1:02:03.
func humanClock(seconds float64) string {
	total := int64(seconds)
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}
