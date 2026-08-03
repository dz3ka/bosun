//go:build chaos

// The manager process this suite drives, and nothing else.
//
// Every other tier of this repository's testing owns the reconciler as a Go
// value: the unit tests call the pure halves directly, and the envtest suites
// construct a reconciler and invoke Reconcile by hand. Neither can be killed,
// and neither is running when a test asserts. This suite's subject is a real
// operating-system process, started against a real cluster, so that killing it
// mid-teardown and restarting it are things a scenario can actually do.
//
// The process is built with the race detector (hack/chaos-e2e.sh builds
// bin/manager-race) and started with GORACE=halt_on_error=1, which is what
// makes a data race attributable: the detector aborts the process the instant
// it sees one, the liveness check inside waitFor notices within a poll
// interval, and the scenario that was waiting is the scenario that caused it.
// Without halt_on_error the report would be a line in a log nobody reads until
// the run ends, sixteen minutes away from the code that provoked it.
package chaos

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// managerBinaryPath is where hack/chaos-e2e.sh puts the race-built manager,
// expressed relative to this package's directory because that is `go test`'s
// working directory. It is a constant rather than an environment variable on
// purpose: the script and the suite are one tool with two halves, and a
// configurable path with a single consumer is a knob nobody would ever turn
// (hack/preview-e2e.sh hardcodes its own equivalents for the same reason).
//
// Distinct from `make build`'s bin/manager: that one is not race-built, and a
// suite that silently accepted it would report a green race audit having
// audited nothing.
const managerBinaryPath = "../../bin/manager-race"

// The manager's two addresses, copied from cmd/main.go, where they are consts
// and not flags (ADR-0006). hack/chaos-e2e.sh pre-flights both for a stale
// process before this suite starts (Hotspot 7): a manager left over from an
// earlier run would answer the readiness poll below while reconciling somebody
// else's cluster.
const (
	probeAddr   = "127.0.0.1:8081"
	metricsAddr = "127.0.0.1:8080"
)

// managerLogTailLines is how much of the manager's log a failure quotes. The
// same 40 hack/preview-e2e.sh's trap dumps, and enough to carry a whole race
// report, which is the thing most worth reading here.
const managerLogTailLines = 40

// raceReportMarker is the string the race detector writes at the head of every
// report it produces ("WARNING: DATA RACE"). Matched on the shorter half so the
// scan is about the finding and not about the exact banner a Go release wraps it
// in; it is also the string README.md's claim is phrased in.
const raceReportMarker = "DATA RACE"

// runningManager is the process the liveness check inside waitFor watches. It
// is package-level because that check has no manager parameter by design (D4):
// every scenario already waits, so folding liveness into the wait gives
// per-scenario attribution with no per-scenario call site to forget.
//
// nil means no manager is running, which is a legitimate state — a scenario
// that killed the manager and is waiting to observe that nothing converges
// while it is down must not have that wait fail for the kill it just performed.
// Tests here never run in parallel (they share one cluster's ports), so this is
// written and read from one goroutine.
var runningManager *managerProcess

// logSegment numbers the log files of one run. A restart opens a new one rather
// than appending, so the log a failure quotes is the log of the process that
// failed and not of its predecessor.
var logSegment int

// managerProcess is one execution of the operator: the binary it came from, the
// file its stderr is going to, and the process itself.
type managerProcess struct {
	bin     string
	logPath string
	cmd     *exec.Cmd

	// logPaths is every segment this value has produced, current one included. A
	// restart opens a new file, so the log of the process that raced is not
	// necessarily the log of the process that is running when the audit reads
	// them — and the audit's claim is about the whole run, not about the segment
	// that happens to be open.
	logPaths []string

	// exited is closed once the process has been reaped. It exists because a
	// dead child that nobody has waited for is a zombie, and a zombie accepts
	// signal 0 exactly like a live process — so the kill -0 liveness check
	// would report "alive" precisely when the manager has just crashed, which is
	// the one case it exists to catch. A goroutine per process calls Wait and
	// closes this instead.
	exited chan struct{}
}

// startManager starts the manager against the cluster in KUBECONFIG and returns
// once it reports ready.
//
// It registers its own teardown: the manager is audited and then killed when the
// test ends, and its log is quoted into the test output if the test failed. A
// scenario that wants the manager dead earlier calls kill itself; killing twice
// is harmless.
func startManager(t *testing.T) *managerProcess {
	t.Helper()

	m := &managerProcess{bin: managerBinaryPath}
	launch(t, m)

	t.Cleanup(func() {
		// Deferred so that the process dies on every path out of here, including
		// the one where the audit below fails the test: a leaked child still holds
		// the ports, and the failure would surface as the *next* scenario timing
		// out on readiness rather than as this one's finding.
		defer m.kill(t)

		if t.Failed() {
			dumpManagerLog(t, m)
		}
		auditManagerRun(t, m)
	})

	return m
}

// auditManagerRun is the last word on the process a test started: it fails the
// test if the manager is not still up, or if anything it logged contains a race
// report.
//
// It exists because liveness is otherwise only checked inside waitFor (D4), and
// every scenario here goes on doing things after its last wait — most of all in
// its own cleanups, where newScenarioNamespace's namespace delete sends bosun
// through a finalizer teardown with no assertion left to notice anything. A race
// provoked in that window aborts the manager under GORACE=halt_on_error=1, no
// wait ever runs again, t.Failed() stays false, the next test binds the freed
// ports, and the run reports green having thrown away the one finding this suite
// exists to produce.
//
// The log scan and not just the liveness check, because the scan is the direct
// form of the claim being made — "no DATA RACE in any manager log" — and it
// holds whatever the process did afterwards: a detector report that did not halt
// anything, or one that halted it for a reason the liveness check would have
// blamed on something else. Every segment is read, not just the open one.
//
// t.Errorf and not t.Fatalf: a Fatal here would Goexit out of the cleanup, and
// what runs after it is the kill.
func auditManagerRun(t *testing.T, m *managerProcess) {
	t.Helper()

	// Asked through managerHealth, which asks about the manager the suite
	// currently considers running, so a scenario that killed its own manager on
	// purpose is not failed for the kill it performed.
	if err := managerHealth(); err != nil {
		t.Errorf("the manager was already gone when %s ended: %v", t.Name(), err)
	}

	for _, path := range m.logPaths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("read the manager log %s back for the race audit: %v", path, err)
			continue
		}
		if strings.Contains(string(content), raceReportMarker) {
			t.Errorf("the race detector reported a data race in %s; last %d lines:\n%s",
				path, managerLogTailLines, logTail(path))
		}
	}
}

// kill stops the manager the way a crash would, and waits for the ports to come
// free.
//
// SIGKILL rather than SIGTERM is the point: SIGTERM runs controller-runtime's
// graceful shutdown, which finishes the reconcile in flight, and a suite that
// only ever stopped the operator politely would never exercise a half-finished
// teardown. Returning before the ports were released would make the next start
// fail to bind — the failure would surface as a readiness timeout somewhere
// else, so it is waited out here where it can be named.
func (m *managerProcess) kill(t *testing.T) {
	t.Helper()

	if m.cmd == nil || m.cmd.Process == nil {
		return
	}

	// An error here means the process was already gone (it crashed, or this is a
	// second kill), which is exactly the state the wait below is about to
	// confirm; there is nothing for a caller to do differently either way.
	_ = m.cmd.Process.Kill()
	<-m.exited

	if runningManager == m {
		runningManager = nil
	}
	m.cmd = nil

	for _, addr := range []string{probeAddr, metricsAddr} {
		deadline := time.Now().Add(portReleaseTimeout)
		for addressIsTaken(addr) {
			if time.Now().After(deadline) {
				t.Fatalf("the manager still holds %s %s after being killed", addr, portReleaseTimeout)
			}
			time.Sleep(pollInterval)
		}
	}
}

// restart kills the manager and brings a fresh one up in its place, into the
// same value: a scenario holds one *managerProcess for its whole life, so the
// restart has to land in the receiver rather than in a new object the caller
// would have to remember to reassign.
//
// This is the operator crashing and being rescheduled, which on a real cluster
// is the ordinary case rather than an exotic one — the interesting half is
// always what the cluster looked like in between.
func (m *managerProcess) restart(t *testing.T) {
	t.Helper()

	m.kill(t)
	launch(t, m)
}

// launch execs the manager into m and blocks until it reports ready. It is a
// function rather than a fourth method so that managerProcess keeps exactly the
// three verbs a scenario is allowed to use.
func launch(t *testing.T, m *managerProcess) {
	t.Helper()

	logSegment++
	m.logPath = filepath.Join(runDir, fmt.Sprintf("manager-%d.log", logSegment))
	m.logPaths = append(m.logPaths, m.logPath)

	log, err := os.Create(m.logPath)
	if err != nil {
		t.Fatalf("create manager log %s: %v", m.logPath, err)
	}

	cmd := exec.Command(m.bin)
	cmd.Stdout = log
	cmd.Stderr = log
	// halt_on_error=1 turns the first data race into an immediate abort, which
	// is what makes the race attributable to the scenario running at the time.
	// Set here as well as in hack/chaos-e2e.sh so a hand-run `go test -tags
	// chaos` audits the same binary under the same rules as the script does.
	cmd.Env = append(os.Environ(), "GORACE=halt_on_error=1")

	if err := cmd.Start(); err != nil {
		log.Close()
		t.Fatalf("start the manager (%s): %v", m.bin, err)
	}

	m.cmd = cmd
	m.exited = make(chan struct{})
	exited := m.exited
	go func() {
		// The error is the process's own exit status, which every reader of it
		// here gets from cmd.ProcessState instead; what this goroutine is for is
		// reaping the child so the liveness check can tell dead from alive.
		_ = cmd.Wait()
		log.Close()
		close(exited)
	}()

	runningManager = m
	waitManagerReady(t, m)
}

// waitManagerReady polls the manager's own /readyz until it answers, and gives
// up early if the process is already gone. The interesting startup failures — a
// port it cannot bind, a kubeconfig it cannot use — all exit immediately, and
// polling a dead process for a minute reports a timeout instead of the reason
// (hack/preview-e2e.sh's manager_is_ready makes the same pairing).
//
// This is deliberately not waitFor: waitFor's liveness check is about a manager
// that died mid-scenario, and reusing it here would mean asking whether the
// manager is alive before anything has started it.
func waitManagerReady(t *testing.T, m *managerProcess) {
	t.Helper()

	deadline := time.Now().Add(managerReadyTimeout)
	for {
		select {
		case <-m.exited:
			dumpManagerLog(t, m)
			t.Fatalf("the manager exited before it became ready: %s", m.cmd.ProcessState)
		default:
		}

		resp, err := http.Get("http://" + probeAddr + "/readyz") //nolint:bodyclose // closed below
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}

		if time.Now().After(deadline) {
			dumpManagerLog(t, m)
			t.Fatalf("timed out after %s waiting for the manager to report ready on %s", managerReadyTimeout, probeAddr)
		}
		time.Sleep(pollInterval)
	}
}

// addressIsTaken reports whether anything is listening on an address. A bare TCP
// connect and not a request, for hack/preview-e2e.sh's reason: the metrics
// endpoint answers an unauthenticated GET with 401, so a port very much taken
// would read as a free one if the question were asked with an HTTP client.
func addressIsTaken(address string) bool {
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// managerHealth reports the error a scenario should fail with when the manager
// it depends on has died, and nil while it is running or while no manager is
// running at all. The race report, if there is one, is in the log tail it
// quotes — a race is the failure this suite exists to catch, and it is written
// to the process's stderr rather than returned by anything a test can call.
//
// The message says what happened and not when: its two callers are a wait that
// was interrupted and a cleanup that found the process already gone, and each
// supplies its own "when" (waitFor, auditManagerRun).
func managerHealth() error {
	m := runningManager
	if m == nil {
		return nil
	}

	select {
	case <-m.exited:
		return fmt.Errorf("the manager exited (%s); last %d lines of %s:\n%s",
			m.cmd.ProcessState, managerLogTailLines, m.logPath, logTail(m.logPath))
	default:
		return nil
	}
}

// dumpManagerLog quotes the end of the manager's log into the test output. The
// scratch directory it lives in does not outlive the run, and on a CI runner it
// does not outlive the job, so a failure that did not say what the manager was
// doing would be unreproducible by construction.
func dumpManagerLog(t *testing.T, m *managerProcess) {
	t.Helper()

	if m.logPath == "" {
		return
	}
	t.Logf("last %d lines of the manager log (%s):\n%s", managerLogTailLines, m.logPath, logTail(m.logPath))
}

func logTail(path string) string {
	content, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("<could not read %s: %v>", path, err)
	}

	lines := strings.Split(strings.TrimRight(string(content), "\n"), "\n")
	if len(lines) > managerLogTailLines {
		lines = lines[len(lines)-managerLogTailLines:]
	}
	return strings.Join(lines, "\n")
}
