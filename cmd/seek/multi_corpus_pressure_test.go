package main

import (
	"testing"
)

// TestSequentialCorpora_ThreeWayMix processes large, empty, and medium folders
// in sequence. The large folder holds twice the read budget. Each build must
// give back all its read weight, and so must the path of the empty folder. Else
// the next plan starts with less budget and can block.
func TestSequentialCorpora_ThreeWayMix(t *testing.T) {
	requireTools(t)
	testReadSemMu.Lock()
	defer testReadSemMu.Unlock()

	const testBudget int64 = 512 * 1024
	restore := swapReadSemaphoreForTest(testBudget)
	defer restore()
	defer goroutineLeakGuard(t)()

	emptyRoot := t.TempDir()
	roots := []struct {
		path  string
		label string
	}{
		{writeRandomFolder(t, 1024*1024, 64*1024), "large"},
		{emptyRoot, "empty"},
		{writeRandomFolder(t, 768*1024, 64*1024), "medium"},
	}
	for _, rc := range roots {
		plan := planSynthCorpus(t, rc.path)
		if _, err := ensureFolderCorpusFresh(t.Context(), plan); err != nil {
			t.Fatalf("corpus[%s]: %v", rc.label, err)
		}
		// The empty folder gives no shard: no document reaches the build. The
		// large and medium folders give one or more.
		n := repositoryShardCount(plan.indexDir, folderRepoName(plan))
		if rc.label == "empty" {
			if n != 0 {
				t.Fatalf("corpus[empty]: want 0 shards, got %d", n)
			}
		} else if n == 0 {
			t.Fatalf("corpus[%s]: no shards produced", rc.label)
		}
		if got := availableWeight(readSemaphore); got != testBudget {
			t.Fatalf("semaphore leak after corpus[%s]: got=%d want=%d", rc.label, got, testBudget)
		}
	}
}
