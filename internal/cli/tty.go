package cli

import "os"

// isTerminal reports whether f refers to an interactive terminal device without
// pulling in a third-party dependency.
func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
