package store

import (
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

func TestStore_RebaseUnpushedOps(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	dev := "dev-1"
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	pushed := journal.Op{Seq: 1, Lamport: 1, Time: t0, Device: dev, Author: "a@x.io", Kind: journal.KindPut, Path: "a.md", Blob: "b1", Size: 1}
	unpushed := journal.Op{Seq: 2, Lamport: 2, Time: t0, Device: dev, Author: "a@x.io", Kind: journal.KindPut, Path: "b.md", Blob: "b2", Size: 2}
	if err := st.AppendOps(dev, []journal.Op{pushed, unpushed}); err != nil {
		t.Fatalf("AppendOps: %v", err)
	}

	origOff, origSHA, ok := st.JournalPrefixAt(dev, 1)
	if !ok {
		t.Fatalf("JournalPrefixAt(1) = false")
	}
	metaBefore, err := st.FoldMeta()
	if err != nil {
		t.Fatalf("FoldMeta: %v", err)
	}

	// Normal path: seqBase=1 <= unpushed.Seq(2) -> no-op with zero DB writes.
	maxSeq, changed, err := st.RebaseUnpushedOps(dev, 1, 1)
	if err != nil || changed || maxSeq != 2 {
		t.Fatalf("no-op RebaseUnpushedOps = (%d, %v, %v), want (2, false, nil)", maxSeq, changed, err)
	}
	metaAfter, err := st.FoldMeta()
	if err != nil {
		t.Fatalf("FoldMeta after no-op: %v", err)
	}
	if metaAfter.FoldGen != metaBefore.FoldGen {
		t.Fatalf("no-op RebaseUnpushedOps bumped fold_gen %d -> %d", metaBefore.FoldGen, metaAfter.FoldGen)
	}

	// Raise seqBase=10 above unpushed.Seq(2): renumbers unpushed to 11 while preserving pushed prefix byte-for-byte.
	maxSeq, changed, err = st.RebaseUnpushedOps(dev, 1, 10)
	if err != nil || !changed || maxSeq != 11 {
		t.Fatalf("RebaseUnpushedOps(1, 10) = (%d, %v, %v), want (11, true, nil)", maxSeq, changed, err)
	}
	newOff, newSHA, ok := st.JournalPrefixAt(dev, 1)
	if !ok || newOff != origOff || newSHA != origSHA {
		t.Fatalf("pushed prefix drifted: (%d, %s, %v) != (%d, %s)", newOff, newSHA, ok, origOff, origSHA)
	}
	gotOps, err := st.DeviceOps(dev)
	if err != nil {
		t.Fatalf("DeviceOps: %v", err)
	}
	if len(gotOps) != 2 || gotOps[0].Seq != 1 || gotOps[1].Seq != 11 {
		t.Fatalf("got ops seq = %v, want [1, 11]", gotOps)
	}
	gotMax, err := st.OwnMaxSeq(dev)
	if err != nil || gotMax != 11 {
		t.Fatalf("OwnMaxSeq = (%d, %v), want (11, nil)", gotMax, err)
	}
	win, ok, err := st.LookupWinner("b.md")
	if err != nil || !ok || win.Seq != 11 {
		t.Fatalf("LookupWinner(b.md) = (%+v, %v, %v), want seq=11", win, ok, err)
	}
	fold, err := st.ReplayFold()
	if err != nil || fold.Target["b.md"].Blob != "b2" {
		t.Fatalf("ReplayFold after rebase = (%+v, %v)", fold.Target["b.md"], err)
	}

	// Direct RebaseUnpushedOpsForSeq bumps again above 20 while leaving seq=1 untouched.
	maxSeq, changed, err = st.RebaseUnpushedOpsForSeq(dev, 1, 20)
	if err != nil || !changed || maxSeq != 21 {
		t.Fatalf("RebaseUnpushedOpsForSeq(1, 20) = (%d, %v, %v), want (21, true, nil)", maxSeq, changed, err)
	}
	unpushedOps, err := st.OwnUnpushedOps(dev, 1)
	if err != nil || len(unpushedOps) != 1 || unpushedOps[0].Seq != 21 {
		t.Fatalf("OwnUnpushedOps = %+v, %v", unpushedOps, err)
	}
}
