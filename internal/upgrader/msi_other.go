//go:build !windows

package upgrader

// msiInstalled: MSI installs exist only on Windows.
func msiInstalled(string) bool { return false }
