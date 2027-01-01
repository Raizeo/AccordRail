package reconciliation

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

type fakeRuleSet string

func (f fakeRuleSet) Version() string { return string(f) }

func (f fakeRuleSet) Reconcile(in ReconciliationInput) (ReconciliationRun, error) {
	return ReconciliationRun{Input: in, Status: Status(f)}, nil
}

// goldenRuns were written by the v1 engine as it was before the registry. Do not
// regenerate them: a difference means a released version changed.
func goldenRuns(t *testing.T) [][]byte {
	t.Helper()
	data, err := os.ReadFile("testdata/v1_runs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Split(bytes.TrimSpace(data), []byte("\n"))
}

func request(t *testing.T, in ReconciliationInput) []byte {
	t.Helper()
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestReplayGoldenV1(t *testing.T) {
	withV2, err := NewRegistry(ruleSetV1{}, fakeRuleSet("v2"))
	if err != nil {
		t.Fatal(err)
	}
	for name, replay := range map[string]func([]byte) (ReconciliationRun, error){
		"released": Replay, "after v2 is registered": withV2.Replay,
	} {
		for i, want := range goldenRuns(t) {
			var recorded ReconciliationRun
			if err := json.Unmarshal(want, &recorded); err != nil {
				t.Fatal(err)
			}
			run, err := replay(request(t, recorded.Input))
			if err != nil {
				t.Fatalf("%s, line %d: %v", name, i+1, err)
			}
			got, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s, line %d:\ngot  %s\nwant %s", name, i+1, got, want)
			}
		}
	}
}

func TestReplayNormalizesInput(t *testing.T) {
	want := request(t, exactMatch())
	var indented bytes.Buffer
	if err := json.Indent(&indented, want, "", "  "); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"indented":    indented.Bytes(),
		"zero offset": bytes.Replace(want, []byte("03:04:05Z"), []byte("03:04:05+00:00"), 1),
		"zero nanos":  bytes.Replace(want, []byte("03:04:05Z"), []byte("03:04:05.000Z"), 1),
	} {
		run, err := Replay(data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := request(t, run.Input); !bytes.Equal(got, want) {
			t.Errorf("%s: input encoded as %s", name, got)
		}
	}
}

func TestReplayRejects(t *testing.T) {
	valid := string(request(t, exactMatch()))
	tests := []struct {
		name, request string
		want          error
	}{
		{"not JSON", "x", ErrInvalidInput},
		{"unknown field", strings.Replace(valid, "{", `{"discount":1,`, 1), ErrInvalidInput},
		{"trailing data", valid + "{}", ErrInvalidInput},
		{"non-UTC time", strings.Replace(valid, "03:04:05Z", "03:04:05+01:00", 1), ErrInvalidInput},
		{"unknown version", strings.Replace(valid, `"v1"`, `"v2"`, 1), ErrUnknownRuleSet},
		{"no version", strings.Replace(valid, `"v1"`, `""`, 1), ErrUnknownRuleSet},
	}
	for _, test := range tests {
		if _, err := Replay([]byte(test.request)); !errors.Is(err, test.want) {
			t.Errorf("%s: error %v, want %v", test.name, err, test.want)
		}
	}
}

func TestRegistrySelectsExactVersion(t *testing.T) {
	registry, err := NewRegistry(fakeRuleSet("v1"), fakeRuleSet("v10"), fakeRuleSet("v2"))
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"v1", "v2", "v10"} {
		run, err := registry.Reconcile(ReconciliationInput{RuleSetVersion: version})
		if err != nil || string(run.Status) != version {
			t.Errorf("%s ran %q: %v", version, run.Status, err)
		}
	}

	_, err = registry.Reconcile(ReconciliationInput{RuleSetVersion: "v3"})
	var unknown *UnknownRuleSetError
	if !errors.As(err, &unknown) || unknown.Version != "v3" || !errors.Is(err, ErrUnknownRuleSet) {
		t.Errorf("error %v, want an UnknownRuleSetError for v3", err)
	}
}

func TestRegistryRejectsWhatJSONCannotHold(t *testing.T) {
	registry, err := NewRegistry(ruleSetV1{}, fakeRuleSet("v2"))
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*ReconciliationInput){
		"transaction":       func(in *ReconciliationInput) { in.TransactionID = "txn-\xff" },
		"agreement version": func(in *ReconciliationInput) { in.AgreementVersionID = "v\xff" },
		"invoice":           func(in *ReconciliationInput) { in.InvoiceID = "inv-\xff" },
		"unit":              func(in *ReconciliationInput) { in.Unit = "\xffkg" },
		"year 10000":        func(in *ReconciliationInput) { in.EvaluatedAt = time.Date(10_000, 1, 1, 0, 0, 0, 0, time.UTC) },
		"year -1":           func(in *ReconciliationInput) { in.EvaluatedAt = time.Date(-1, 12, 31, 0, 0, 0, 0, time.UTC) },
	} {
		for _, version := range []string{"v1", "v2"} {
			in := exactMatch()
			in.RuleSetVersion = version
			change(&in)
			if run, err := registry.Reconcile(in); !errors.Is(err, ErrInvalidInput) || run.Status != "" {
				t.Errorf("%s under %s: %+v, %v; want ErrInvalidInput and no run", name, version, run, err)
			}
		}
	}
}

func TestNewRegistryRejects(t *testing.T) {
	if _, err := NewRegistry(fakeRuleSet("v1"), fakeRuleSet("v1")); !errors.Is(err, ErrDuplicateRuleSet) {
		t.Errorf("duplicate: %v", err)
	}
	for _, version := range []string{"", "latest", "V1", "v0", "v01", "v1.1", "v1-draft", " v1", "v1\n"} {
		if _, err := NewRegistry(fakeRuleSet(version)); !errors.Is(err, ErrInvalidRuleSetVersion) {
			t.Errorf("version %q: %v", version, err)
		}
	}
}
