package upgrader

import (
	"strings"
	"testing"
)

func TestMSIOwns(t *testing.T) {
	exe := `C:\Program Files\go-tangra\inventory-agent\inventory-agent.exe`
	cases := []struct {
		typ, dir, exe string
		want          bool
	}{
		{"msi", `C:\Program Files\go-tangra\inventory-agent\`, exe, true},
		{"msi", `c:\program files\GO-TANGRA\inventory-agent`, exe, true},
		{"msi", `C:\Other\`, exe, false},
		{"binary", `C:\Program Files\go-tangra\inventory-agent\`, exe, false},
		{"msi", "", exe, false},
		{"msi", `C:\Program Files\go-tangra\inventory-agent\`, "", false},
	}
	for _, c := range cases {
		// filepath on Linux does not know backslashes: compare on the
		// Windows form only where both sides use the same separators.
		if got := msiOwns(c.typ, strings.ReplaceAll(c.dir, `\`, "/"), strings.ReplaceAll(c.exe, `\`, "/")); got != c.want {
			t.Errorf("msiOwns(%q, %q, %q) = %v, want %v", c.typ, c.dir, c.exe, got, c.want)
		}
	}
}

func TestMSIInstallArgs(t *testing.T) {
	got := strings.Join(msiInstallArgs("/stage/4.5.0/inventory-agent-windows-amd64.msi"), " ")
	want := "/i /stage/4.5.0/inventory-agent-windows-amd64.msi /qn /norestart /l*v /stage/4.5.0/inventory-agent-windows-amd64.msiexec.log"
	if got != want {
		t.Fatalf("args = %s", got)
	}
	for _, ok := range []int{0, 3010, 1641} {
		if err := msiResult(ok); err != nil {
			t.Errorf("exit %d: %v", ok, err)
		}
	}
	for code, want := range map[int]string{1603: "1603", 1618: "in progress", 1638: "exit code 1638"} {
		if err := msiResult(code); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("exit %d: %v", code, err)
		}
	}
}
