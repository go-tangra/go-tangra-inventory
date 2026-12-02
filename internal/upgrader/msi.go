package upgrader

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// The MSI package (packaging/windows/inventory-agent.wxs) registers the
// agent it installed under HKLM\SOFTWARE\go-tangra\inventory-agent:
// InstallType "msi" and InstallDir, the folder of inventory-agent.exe. The
// key belongs to the MSI component of the executable, so it disappears with
// the package.
const (
	MSIRegistryKey   = `SOFTWARE\go-tangra\inventory-agent`
	MSIInstallType   = "InstallType"
	MSIInstallDir    = "InstallDir"
	msiExitReboot    = 3010 // ERROR_SUCCESS_REBOOT_REQUIRED
	msiExitRebooting = 1641 // ERROR_SUCCESS_REBOOT_INITIATED
)

// msiOwns reports whether the MSI registration (InstallType, InstallDir)
// names the folder of the running executable exe.
func msiOwns(installType, installDir, exe string) bool {
	if installType != "msi" || installDir == "" || exe == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(installDir), filepath.Clean(filepath.Dir(exe)))
}

// msiInstallArgs is the msiexec command line of an MSI upgrade (or of the
// rollback to the previous MSI): a silent install of the staged package
// without a reboot, logged verbosely next to it. The package's
// MajorUpgrade (AllowDowngrades) replaces whichever version is installed,
// keeping the configuration in %ProgramData%.
func msiInstallArgs(artifact string) []string {
	return []string{"/i", artifact, "/qn", "/norestart", "/l*v", msiLogFile(artifact)}
}

// msiLogFile is the msiexec log of an artifact (in the staging directory).
func msiLogFile(artifact string) string {
	return strings.TrimSuffix(artifact, filepath.Ext(artifact)) + ".msiexec.log"
}

// msiResult maps the msiexec exit code to an error: 0 and the "succeeded,
// reboot required/initiated" codes are success.
func msiResult(code int) error {
	switch code {
	case 0, msiExitReboot, msiExitRebooting:
		return nil
	case 1618:
		return errors.New("msiexec: another installation is in progress (1618)")
	case 1603:
		return errors.New("msiexec: fatal error during installation (1603), see the msiexec log in the staging directory")
	}
	return fmt.Errorf("msiexec: exit code %d, see the msiexec log in the staging directory", code)
}
