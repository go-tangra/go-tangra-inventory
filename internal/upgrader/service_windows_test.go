//go:build windows

package upgrader

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

type fakeSCM struct {
	calls   []string
	stopErr error
}

func (f *fakeSCM) Stop(context.Context) error { f.calls = append(f.calls, "stop"); return f.stopErr }
func (f *fakeSCM) Start() error               { f.calls = append(f.calls, "start"); return nil }

type fakeRun struct {
	name string
	args []string
	err  error
}

func (f *fakeRun) Run(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
	f.name, f.args = name, args
	return nil, f.err
}

func TestWindowsInstaller(t *testing.T) {
	scm := &fakeSCM{}
	var started *exec.Cmd
	w := &Windows{SCM: scm, Start: func(c *exec.Cmd) error { started = c; return nil },
		Swap:    func(n, t string) (string, error) { scm.calls = append(scm.calls, "swap"); return t + ".prev", nil },
		Restore: func(p, t string) error { scm.calls = append(scm.calls, "restore"); return nil }}
	if w.Supported("binary") != nil || w.Supported("msi") != nil || w.Supported("deb") == nil {
		t.Fatal("supported")
	}
	if err := w.StartHelper(context.Background(), `C:\stage\helper.exe`, `C:\stage\state.json`, "r"); err != nil {
		t.Fatal(err)
	}
	if started.SysProcAttr.CreationFlags != windows.DETACHED_PROCESS|windows.CREATE_NEW_PROCESS_GROUP|windows.CREATE_BREAKAWAY_FROM_JOB ||
		strings.Join(started.Args[1:], " ") != `upgrade-apply -state C:\stage\state.json` {
		t.Fatalf("helper = %v %+v", started.Args, started.SysProcAttr)
	}
	if _, err := w.SwapBinary(context.Background(), "new.exe", `C:\agent\inventory-agent.exe`); err != nil {
		t.Fatal(err)
	}
	if err := w.RestartService(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := w.RestoreBinary(context.Background(), "p", "t"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(scm.calls, ","); got != "stop,swap,stop,start,stop,restore" {
		t.Fatalf("SCM sequence = %s", got)
	}
	if w.InstallPackage(context.Background(), "deb", "x", false) == nil {
		t.Fatal("packages on Windows")
	}
	run := &fakeRun{}
	w.Run = run
	if err := w.InstallPackage(context.Background(), "msi", `C:\stage\4.5.0\agent.msi`, true); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(run.name, `\System32\msiexec.exe`) || strings.Join(run.args, " ") != `/i C:\stage\4.5.0\agent.msi /qn /norestart /l*v C:\stage\4.5.0\agent.msiexec.log` {
		t.Fatalf("msiexec = %s %v", run.name, run.args)
	}
	run.err = errors.New("not started")
	if w.InstallPackage(context.Background(), "msi", "x.msi", false) == nil {
		t.Fatal("msiexec error swallowed")
	}
	scm.stopErr = errors.New("access denied")
	if _, err := w.SwapBinary(context.Background(), "n", "t"); err == nil {
		t.Fatal("stop error swallowed")
	}
}
