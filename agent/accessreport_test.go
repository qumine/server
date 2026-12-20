package agent

import (
	"testing"

	agentv1 "github.com/qumine/server/api/agent/v1"

	"github.com/qumine/server/console"
)

// accessReporterFunc is an accessReporter.
type accessReporterFunc func() *agentv1.AccessReport

func (f accessReporterFunc) Report() *agentv1.AccessReport { return f() }

// Access files stay readable after exit. The last CPU and memory sample
// must disappear immediately, even before the sampler's next tick.
func TestStatusAcrossServerExit(t *testing.T) {
	st := &state{preparing: true, dataDir: t.TempDir()}
	t.Cleanup(st.usage.stop)
	var calls int
	st.access = accessReporterFunc(func() *agentv1.AccessReport {
		calls++
		if !st.mu.TryLock() {
			t.Error("Report called with the state locked")
		} else {
			st.mu.Unlock()
		}
		return &agentv1.AccessReport{Generation: 5}
	})
	if got := st.Status(); got.State != agentv1.StateStarting || got.Access != nil || calls != 0 {
		t.Errorf("while preparing: %+v, %d reads", got, calls)
	}

	con := console.New(console.NewBuffer(10))
	if err := con.Start(console.Spec{Path: "/bin/sh", Args: []string{"-c", "exit 0"}}); err != nil {
		t.Fatal(err)
	}
	<-con.Done()
	st.proc, st.preparing = con, false
	st.resources = &sampler{res: &agentv1.Resources{Session: "s1"}}
	got := st.Status()
	if got.State != agentv1.StateStopped || got.Resources != nil || got.Access == nil || got.Access.Generation != 5 {
		t.Errorf("after exit, want access and no resources: %+v", got)
	}
}
