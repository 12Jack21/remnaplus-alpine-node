package stats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

type accountingReaderStub struct {
	counters   map[string]int64
	generation string
}

func (s *accountingReaderStub) ReadAccountingCounters(context.Context) (map[string]int64, string, error) {
	return s.counters, s.generation, nil
}

func TestAccountingSnapshotReplaysPendingUntilAcknowledged(t *testing.T) {
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{
		"user>>>29>>>traffic>>>uplink":   10,
		"user>>>29>>>traffic>>>downlink": 20,
	}}
	service := NewAccountingSnapshotService(reader, filepath.Join(t.TempDir(), "accounting.json"))
	baseline, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	reader.counters["user>>>29>>>traffic>>>uplink"] = 25
	reader.counters["user>>>29>>>traffic>>>downlink"] = 40
	first, err := service.Snapshot(context.Background(), baseline.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if first.Users[0].Uplink != "15" {
		t.Fatalf("uplink = %s, want 15", first.Users[0].Uplink)
	}
	if first.Users[0].Downlink != "20" {
		t.Fatalf("downlink = %s, want 20", first.Users[0].Downlink)
	}
	reader.counters["user>>>29>>>traffic>>>uplink"] = 40
	reader.counters["user>>>29>>>traffic>>>downlink"] = 70
	replay, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if replay.SampleID != first.SampleID || replay.Users[0].Uplink != "15" {
		t.Fatalf("pending sample was not replayed: %+v", replay)
	}
	if replay.Users[0].Downlink != "20" {
		t.Fatalf("replayed downlink = %s, want 20", replay.Users[0].Downlink)
	}
	next, err := service.Snapshot(context.Background(), first.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if next.Users[0].Uplink != "15" {
		t.Fatalf("next uplink = %s, want 15", next.Users[0].Uplink)
	}
	repeated, err := service.Snapshot(context.Background(), first.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if repeated.SampleID != next.SampleID || repeated.Users[0].Uplink != "15" {
		t.Fatalf("repeated acknowledgement changed pending sample: %+v", repeated)
	}
	for _, diagnostic := range repeated.Diagnostics {
		if diagnostic.Code == "ACCOUNTING_ACK_UNKNOWN" {
			t.Fatalf("repeated acknowledgement was reported unknown: %+v", repeated.Diagnostics)
		}
	}
	unknown, err := service.Snapshot(context.Background(), "unknown-sample")
	if err != nil {
		t.Fatal(err)
	}
	foundUnknown := false
	for _, diagnostic := range unknown.Diagnostics {
		foundUnknown = foundUnknown || diagnostic.Code == "ACCOUNTING_ACK_UNKNOWN"
	}
	if !foundUnknown {
		t.Fatalf("unknown acknowledgement diagnostic missing: %+v", unknown.Diagnostics)
	}
}

func TestAccountingSnapshotQuarantineKeepsTrafficThatFollowedTheSample(t *testing.T) {
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{
		"outbound>>>DIRECT>>>downlink": 10,
	}}
	service := NewAccountingSnapshotService(reader, filepath.Join(t.TempDir(), "accounting.json"))
	baseline, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	reader.counters["outbound>>>DIRECT>>>downlink"] = 30
	aggregateOnly, err := service.Snapshot(context.Background(), baseline.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if len(aggregateOnly.Users) != 0 || len(aggregateOnly.Outbounds) != 1 {
		t.Fatalf("aggregate-only sample = %#v", aggregateOnly)
	}

	reader.counters["outbound>>>DIRECT>>>downlink"] = 70
	reader.counters["user>>>42>>>traffic>>>downlink"] = 40
	next, err := service.Snapshot(context.Background(), "", aggregateOnly.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if next.SampleID == aggregateOnly.SampleID {
		t.Fatal("quarantine did not replace the pending sample")
	}
	if !hasAccountingDiagnostic(next.Diagnostics, "ACCOUNTING_QUARANTINED") || hasAccountingDiagnostic(next.Diagnostics, "ACCOUNTING_REBASELINE") {
		t.Fatalf("quarantine diagnostics = %#v", next.Diagnostics)
	}
	if len(next.Users) != 1 || next.Users[0].Username != "42" || next.Users[0].Downlink != "40" {
		t.Fatalf("traffic after the quarantined sample = %#v, want user 42 downlink 40", next.Users)
	}

	reader.counters["outbound>>>DIRECT>>>downlink"] = 80
	reader.counters["user>>>42>>>traffic>>>downlink"] = 50
	following, err := service.Snapshot(context.Background(), next.SampleID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(following.Users) != 1 || following.Users[0].Downlink != "10" {
		t.Fatalf("following delta = %#v, want user 42 downlink 10", following.Users)
	}
}

func TestAccountingSnapshotRejectsConflictingActionsWithoutMutatingPendingSample(t *testing.T) {
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{
		"user>>>42>>>traffic>>>downlink": 10,
	}}
	service := NewAccountingSnapshotService(reader, filepath.Join(t.TempDir(), "accounting.json"))
	baseline, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	reader.counters["user>>>42>>>traffic>>>downlink"] = 20
	pending, err := service.Snapshot(context.Background(), baseline.SampleID)
	if err != nil {
		t.Fatal(err)
	}

	conflicted, err := service.Snapshot(context.Background(), pending.SampleID, pending.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if conflicted.SampleID != pending.SampleID || !hasAccountingDiagnostic(conflicted.Diagnostics, "ACCOUNTING_ACTION_INVALID") {
		t.Fatalf("conflicting action mutated or was not diagnosed: %#v", conflicted)
	}

	replay, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if replay.SampleID != pending.SampleID || replay.Users[0].Downlink != "10" {
		t.Fatalf("pending sample changed after conflicting action: %#v", replay)
	}
}

func hasAccountingDiagnostic(diagnostics []AccountingDiagnostic, code string) bool {
	for _, diagnostic := range diagnostics {
		if diagnostic.Code == code {
			return true
		}
	}
	return false
}

func TestAccountingSnapshotAcceptsLegacyThreePartUserCounter(t *testing.T) {
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{"user>>>29>>>uplink": 10}}
	service := NewAccountingSnapshotService(reader, filepath.Join(t.TempDir(), "accounting.json"))
	baseline, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	reader.counters["user>>>29>>>uplink"] = 19
	sample, err := service.Snapshot(context.Background(), baseline.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if len(sample.Users) != 1 || sample.Users[0].Uplink != "9" {
		t.Fatalf("legacy user counter = %+v, want 9 uplink", sample.Users)
	}
}

func TestAccountingSnapshotEmitsUserCreatedAfterBaseline(t *testing.T) {
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{
		"user>>>29>>>traffic>>>uplink":   10,
		"user>>>29>>>traffic>>>downlink": 20,
	}}
	service := NewAccountingSnapshotService(reader, filepath.Join(t.TempDir(), "accounting.json"))
	baseline, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	reader.counters["user>>>42>>>traffic>>>uplink"] = 12
	reader.counters["user>>>42>>>traffic>>>downlink"] = 7
	sample, err := service.Snapshot(context.Background(), baseline.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if len(sample.Users) != 1 || sample.Users[0].Username != "42" {
		t.Fatalf("users = %+v, want only newly created user", sample.Users)
	}
	if sample.Users[0].Uplink != "12" || sample.Users[0].Downlink != "7" {
		t.Fatalf("new user delta = %+v, want 12 uplink and 7 downlink", sample.Users[0])
	}
}

func TestAccountingSnapshotOmitsUnchangedZeroDeltaUserRows(t *testing.T) {
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{
		"user>>>29>>>traffic>>>uplink":   10,
		"user>>>29>>>traffic>>>downlink": 20,
		"outbound>>>DIRECT>>>uplink":     5,
	}}
	service := NewAccountingSnapshotService(reader, filepath.Join(t.TempDir(), "accounting.json"))
	baseline, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	sample, err := service.Snapshot(context.Background(), baseline.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if len(sample.Users) != 0 {
		t.Fatalf("users = %+v, want no unchanged zero-delta rows", sample.Users)
	}
}

func TestAccountingSnapshotAggregatesLegacyAndCanonicalCounters(t *testing.T) {
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{
		"user>>>29>>>traffic>>>uplink": 10,
		"user>>>29>>>uplink":           100,
	}}
	service := NewAccountingSnapshotService(reader, filepath.Join(t.TempDir(), "accounting.json"))
	baseline, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	reader.counters["user>>>29>>>traffic>>>uplink"] = 25
	reader.counters["user>>>29>>>uplink"] = 106
	sample, err := service.Snapshot(context.Background(), baseline.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if len(sample.Users) != 1 || sample.Users[0].Uplink != "21" {
		t.Fatalf("aggregated user counter = %+v, want 21 uplink", sample.Users)
	}
}

func TestAccountingSnapshotKeepsDeltaStableWhenCounterSpellingChanges(t *testing.T) {
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{
		"user>>>29>>>uplink": 100,
	}}
	service := NewAccountingSnapshotService(reader, filepath.Join(t.TempDir(), "accounting.json"))
	baseline, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	reader.counters = map[string]int64{"user>>>29>>>traffic>>>uplink": 120}
	sample, err := service.Snapshot(context.Background(), baseline.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if len(sample.Users) != 1 || sample.Users[0].Uplink != "20" {
		t.Fatalf("spelling migration delta = %+v, want 20 uplink", sample.Users)
	}
}

func TestAccountingSnapshotReportsUnsupportedRecognizedCounter(t *testing.T) {
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{
		"user>>>29>>>other>>>foo>>>uplink": 10,
		"system>>>cpu>>>uplink":            20,
	}}
	service := NewAccountingSnapshotService(reader, filepath.Join(t.TempDir(), "accounting.json"))
	sample, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sample.Users) != 0 {
		t.Fatalf("users = %+v, want empty", sample.Users)
	}
	if len(sample.Diagnostics) != 2 || sample.Diagnostics[1].Code != "ACCOUNTING_COUNTER_FORMAT_UNSUPPORTED" {
		t.Fatalf("diagnostics = %+v", sample.Diagnostics)
	}
}

func TestAccountingSnapshotPreservesMaxInt64AndRebaselines(t *testing.T) {
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{"outbound>>>DIRECT>>>downlink": math.MaxInt64 - 10}}
	service := NewAccountingSnapshotService(reader, filepath.Join(t.TempDir(), "accounting.json"))
	baseline, err := service.Snapshot(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	reader.counters["outbound>>>DIRECT>>>downlink"] = math.MaxInt64
	sample, err := service.Snapshot(context.Background(), baseline.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if sample.Outbounds[0].Downlink != "10" {
		t.Fatalf("downlink = %s, want 10", sample.Outbounds[0].Downlink)
	}
	reader.generation = "xray-2"
	reader.counters["outbound>>>DIRECT>>>downlink"] = 1
	rebaseline, err := service.Snapshot(context.Background(), sample.SampleID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rebaseline.Outbounds) != 0 || rebaseline.Diagnostics[0].Code != "ACCOUNTING_REBASELINE" {
		t.Fatalf("unexpected rebaseline: %+v", rebaseline)
	}
}

func TestAccountingJournalEncodingCompatibility(t *testing.T) {
	// This was the exact on-disk encoder before literal counter separators.
	path := filepath.Join(t.TempDir(), "journal.json")
	legacy := accountingJournal{Pending: &accountingPending{
		Generation: "xray-1", SampleID: "old", SampledAt: "2026-12-30T12:00:00Z",
		Diagnostics: []AccountingDiagnostic{{Code: "EXAMPLE", Message: "<test>&\"\n"}},
		From:        map[string]string{"user>>>29>>>uplink": "9007199254740993"},
		To:          map[string]string{"user>>>29>>>traffic>>>uplink": "9007199254740996"},
	}}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{
		"user>>>29>>>traffic>>>uplink": 9007199254740997,
		"inbound>>><a&b>\n>>>downlink": math.MaxInt64,
	}}
	service := NewAccountingSnapshotService(reader, path)
	replayed, err := service.Snapshot(t.Context(), "")
	if err != nil || !reflect.DeepEqual(replayed, accountingResponse(legacy.Pending, nil)) {
		t.Fatalf("legacy replay = %+v, err = %v", replayed, err)
	}
	next, err := service.Snapshot(t.Context(), replayed.SampleID)
	if err != nil || len(next.Users) != 1 || next.Users[0].Uplink != "1" || len(next.Inbounds) != 1 || next.Inbounds[0].Downlink != "9223372036854775807" {
		t.Fatalf("new sample = %+v, err = %v", next, err)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A rollback relies on the original json.Unmarshal reader.
	var rollback accountingJournal
	if err := json.Unmarshal(raw, &rollback); err != nil {
		t.Fatal(err)
	}
	if rollback.Acknowledged == nil || rollback.Acknowledged.SampleID != "old" || !reflect.DeepEqual(rollback.Acknowledged.Counters, legacy.Pending.To) ||
		rollback.Pending == nil || !reflect.DeepEqual(accountingResponse(rollback.Pending, nil), next) {
		t.Fatal("rollback lost the checkpoint or changed pending bytes")
	}
}

func TestAccountingJournalSize(t *testing.T) {
	s := NewAccountingSnapshotService(nil, filepath.Join(t.TempDir(), "journal.json"))
	counters := make(map[string]string, 2000)
	for i := range 1000 {
		for _, dir := range []string{"uplink", "downlink"} {
			counters[fmt.Sprintf("user>>>%d>>>traffic>>>%s", i, dir)] = "999999"
		}
	}
	journal := accountingJournal{Acknowledged: &accountingCheckpoint{Counters: counters}}
	for _, copies := range []int{1, 3} {
		if copies == 3 {
			journal.Pending = &accountingPending{From: counters, To: counters}
		}
		old, err := json.Marshal(journal)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.write(journal); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(s.path)
		if err != nil {
			t.Fatal(err)
		}
		// Nine '>' per key, five bytes saved each. Encode adds one newline.
		want := len(old) - copies*len(counters)*9*5 + 1
		if info.Size() != int64(want) || info.Mode().Perm() != 0600 {
			t.Fatalf("journal size=%d want=%d permissions=%o", info.Size(), want, info.Mode().Perm())
		}
		decoded, err := s.read()
		if err != nil || !reflect.DeepEqual(decoded, journal) {
			t.Fatalf("counter maps changed, err=%v", err)
		}
	}
}

type unavailableAccountingReader struct{}

func (unavailableAccountingReader) ReadAccountingCounters(context.Context) (map[string]int64, string, error) {
	return nil, "", errors.New("offline")
}

func TestAccountingJournalRestartAfterCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.json")
	reader := &accountingReaderStub{generation: "xray-1", counters: map[string]int64{"user>>>29>>>uplink": 10}}
	service := NewAccountingSnapshotService(reader, path)
	first, err := service.Snapshot(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	service.reader = unavailableAccountingReader{}
	if _, err := service.Snapshot(t.Context(), first.SampleID); err == nil {
		t.Fatal("expected reader failure")
	}
	reader.counters["user>>>29>>>uplink"] = 19
	restarted := NewAccountingSnapshotService(reader, path)
	next, err := restarted.Snapshot(t.Context(), first.SampleID)
	if err != nil || len(next.Users) != 1 || next.Users[0].Uplink != "9" || len(next.Diagnostics) != 0 {
		t.Fatalf("checkpoint lost across restart: %+v err=%v", next, err)
	}
}
