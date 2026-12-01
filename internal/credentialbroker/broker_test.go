package credentialbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	shared "github.com/hollis-labs/libs/security/secrets"
)

func binding() Binding {
	return Binding{ID: strings.Repeat("a", 32), Connector: "postgres", Operation: "provision", Digest: "hmac-sha256:bound-arguments"}
}
func TestPreparedValuesPersistBeforeDispatchAndNeverEnterReceipts(t *testing.T) {
	b := New(filepath.Join(t.TempDir(), "broker"))
	d, err := b.Prepare(context.Background(), binding(), []string{"runtime", "migration"})
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range d.Values() {
		r, resolveErr := shared.New().Resolve(context.Background(), d.Receipt().References[name])
		if resolveErr != nil || r.Secret.Reveal() != v {
			t.Fatal("issued credential is not readable through shared private-file resolver")
		}
		data, _ := json.Marshal(d)
		if strings.Contains(string(data), v) || strings.Contains(fmt.Sprintf("%+v %#v", d, d), v) {
			t.Fatal("receipt contains secret")
		}
		if len(v) != 43 {
			t.Fatal("credential entropy encoding changed")
		}
	}
	if d.Receipt().State != "prepared" {
		t.Fatal("not prepared")
	}
	if err = d.Start(); err != nil {
		t.Fatal(err)
	}
	if err = d.Finish(true); err != nil {
		t.Fatal(err)
	}
	if d.Receipt().State != "completed" || len(d.Values()) != 0 {
		t.Fatal("dispatch not closed")
	}
	// A newly constructed broker after a restart cannot replay an issuance.
	if _, err = New(b.root).Prepare(context.Background(), binding(), []string{"runtime"}); err == nil {
		t.Fatal("completed issuance replayed")
	}
}
func TestSameIDCannotRaceOrRebind(t *testing.T) {
	root := filepath.Join(t.TempDir(), "broker")
	var success atomic.Int32
	var wg sync.WaitGroup
	for n := 0; n < 12; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := New(root).Prepare(context.Background(), binding(), []string{"runtime"}); err == nil {
				success.Add(1)
			}
		}()
	}
	wg.Wait()
	if success.Load() != 1 {
		t.Fatal("concurrent issuance was not exclusive")
	}
	b := binding()
	b.Connector = "another"
	b.Digest = "different"
	if _, err := New(root).Prepare(context.Background(), b, []string{"runtime"}); err == nil {
		t.Fatal("existing ID was rebound")
	}
}

type brokenRandom struct{}

func (brokenRandom) Read([]byte) (int, error) { return 0, errors.New("entropy unavailable") }
func TestInterruptedPreparationAndDispatchFailClosed(t *testing.T) {
	for _, phase := range []string{"generate", "persist", "dispatch"} {
		t.Run(phase, func(t *testing.T) {
			b := New(filepath.Join(t.TempDir(), "broker"))
			if phase == "generate" {
				b.random = brokenRandom{}
			}
			if phase == "persist" {
				if err := os.MkdirAll(b.root, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(b.root, "secrets"), []byte("not a directory"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			d, err := b.Prepare(context.Background(), binding(), []string{"runtime"})
			if phase == "dispatch" {
				if err != nil {
					t.Fatal(err)
				}
				if err = os.Mkdir(filepath.Join(d.dir, "dispatching.json"), 0o700); err != nil {
					t.Fatal(err)
				}
				if d.Start() == nil {
					t.Fatal("dispatch without durable marker")
				}
			} else if err == nil || d != nil {
				t.Fatal("failed preparation produced a dispatch")
			}
			if _, err = New(b.root).Prepare(context.Background(), binding(), []string{"runtime"}); err == nil {
				t.Fatal("uncertain issuance reused")
			}
		})
	}
}
func TestUncertainResultRetainsCredentialForReconciliation(t *testing.T) {
	b := New(filepath.Join(t.TempDir(), "broker"))
	d, err := b.Prepare(context.Background(), binding(), []string{"runtime"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Start() != nil || d.Finish(false) != nil {
		t.Fatal("lifecycle failed")
	}
	if d.Receipt().State != "uncertain" {
		t.Fatal("uncertainty lost")
	}
	if _, err = shared.New().Resolve(context.Background(), d.Receipt().References["runtime"]); err != nil {
		t.Fatal("uncertain credential was deleted")
	}
}

func TestFailedOutcomePersistenceCannotReplay(t *testing.T) {
	b := New(filepath.Join(t.TempDir(), "broker"))
	d, err := b.Prepare(context.Background(), binding(), []string{"runtime"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(d.dir, "completed.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if d.Finish(true) == nil {
		t.Fatal("outcome persistence failure ignored")
	}
	if d.Receipt().State != "dispatching" || len(d.Values()) != 0 {
		t.Fatal("failed finish lost uncertainty or retained dispatch values")
	}
	if _, err := New(b.root).Prepare(context.Background(), binding(), []string{"runtime"}); err == nil {
		t.Fatal("failed outcome was replayed")
	}
}

// memRecorder keeps receipts in memory, as a database-backed recorder would.
type memRecorder struct {
	mu       sync.Mutex
	receipts map[string][]Receipt
}

func (m *memRecorder) Reserve(_ context.Context, r Receipt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, taken := m.receipts[r.ID]; taken {
		return errors.New("reserved")
	}
	m.receipts[r.ID] = []Receipt{r}
	return nil
}

func (m *memRecorder) Record(_ context.Context, r Receipt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, got := range m.receipts[r.ID] {
		if got.State == r.State {
			return errors.New("recorded")
		}
	}
	m.receipts[r.ID] = append(m.receipts[r.ID], r)
	return nil
}

// A recorder replaces the receipt files: its reservation is the exclusive one, every lifecycle
// state reaches it in order, and no receipt directory is created. The issued secrets stay files.
func TestARecorderKeepsTheReceiptsInsteadOfFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "broker")
	rec := &memRecorder{receipts: map[string][]Receipt{}}
	var success atomic.Int32
	var wg sync.WaitGroup
	for n := 0; n < 8; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if d, err := New(root, WithRecorder(rec)).Prepare(context.Background(), binding(), []string{"runtime"}); err == nil {
				success.Add(1)
				if d.Start() != nil || d.Finish(true) != nil {
					t.Error("lifecycle failed")
				}
			}
		}()
	}
	wg.Wait()
	if success.Load() != 1 {
		t.Fatalf("%d issuances prepared, want exactly one", success.Load())
	}
	var states []string
	for _, r := range rec.receipts[binding().ID] {
		states = append(states, r.State)
		data, _ := json.Marshal(r)
		if strings.Contains(string(data), "\"values\"") {
			t.Fatal("a receipt carries values")
		}
	}
	if strings.Join(states, ",") != "preparing,prepared,dispatching,completed" {
		t.Fatalf("receipts = %v", states)
	}
	if _, err := os.Stat(filepath.Join(root, binding().ID)); !os.IsNotExist(err) {
		t.Fatalf("a receipt directory was created beside the recorder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "secrets", "issued", binding().ID, "runtime")); err != nil {
		t.Fatalf("the issued secret is not a file under the root: %v", err)
	}
}

// An issuance id names a directory: anything but the id form is refused by
// Prepare and by the file recorder itself, and nothing is written outside
// the root.
func TestAnIssuanceIDCannotNameAPathOutsideTheRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "broker")
	ids := []string{"../escape", "..", "/tmp/abs", "a/b", strings.Repeat("a", 31) + "/", strings.Repeat("A", 32), ""}
	for _, id := range ids {
		bind := binding()
		bind.ID = id
		if _, err := New(root).Prepare(context.Background(), bind, []string{"runtime"}); err == nil {
			t.Fatalf("Prepare accepted the id %q", id)
		}
		rec := FileRecorder{Root: root}
		r := Receipt{Binding: bind, State: "preparing", References: map[string]string{}}
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := rec.Reserve(context.Background(), r); err == nil {
			t.Fatalf("Reserve accepted the id %q", id)
		}
		if err := rec.Record(context.Background(), r); err == nil {
			t.Fatalf("Record accepted the id %q", id)
		}
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "broker" {
		t.Fatalf("something was written beside the root: %v", entries)
	}
	if inside, _ := os.ReadDir(root); len(inside) != 0 {
		t.Fatalf("a refused id wrote under the root: %v", inside)
	}
	// A receipt state is one of the lifecycle's.
	good := binding()
	if err := (FileRecorder{Root: root}).Reserve(context.Background(), Receipt{Binding: good, State: "../x"}); err == nil {
		t.Fatal("a receipt with an unknown state was written")
	}
}
