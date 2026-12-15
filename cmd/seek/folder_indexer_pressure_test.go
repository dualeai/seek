package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestEnsureFolderCorpusFresh_BeyondInFlightBudget indexes a folder that holds
// three times the test readSemaphore budget, through the real folder pipeline.
// The consumer must release the weight of a document before the last Finish,
// so the reads go on. Else the build waits until the go test timeout, which
// prints each goroutine. With a shardMax of 1.25 MiB, the build writes two
// shards.
func TestEnsureFolderCorpusFresh_BeyondInFlightBudget(t *testing.T) {
	const testBudget int64 = 512 * 1024     // 512 KiB
	const fileSize int64 = 64 * 1024        // 64 KiB
	const totalBytes int64 = 3 * 512 * 1024 // 1.5 MiB > budget
	swapForTest(t, &shardMax, 1280*1024)
	plan := testFolderIndexUnderBudgetPressure(
		t,
		testBudget,
		totalBytes,
		fileSize,
		"BEYOND_BUDGET_BEACON_F00DCAFE",
	)
	if n := repositoryShardCount(plan.indexDir, folderRepoName(plan)); n != 2 {
		t.Fatalf("shards=%d, want 2", n)
	}
}

// TestEnsureFolderCorpusFresh_ManySmallFilesOverBudget indexes 8 KiB files
// that hold four times the budget: many small Acquire and Release cycles in
// place of a few large ones. The beacon search proves that the build is
// searchable.
func TestEnsureFolderCorpusFresh_ManySmallFilesOverBudget(t *testing.T) {
	const testBudget int64 = 256 * 1024  // 256 KiB
	const fileSize int64 = 8 * 1024      // 8 KiB
	const totalBytes int64 = 1024 * 1024 // 1 MiB = 4× budget
	testFolderIndexUnderBudgetPressure(
		t,
		testBudget,
		totalBytes,
		fileSize,
		"MANY_SMALL_FILES_BEACON_FEEDFACE",
	)
}

// testFolderIndexUnderBudgetPressure indexes a random folder of totalBytes in
// files of fileSize, plus a beacon file, under a read budget of testBudget. It
// checks that the folder is searchable, that the budget is free again, and
// that a search finds the beacon. It returns the plan of the folder.
func testFolderIndexUnderBudgetPressure(
	t *testing.T,
	testBudget int64,
	totalBytes int64,
	fileSize int64,
	beacon string,
) node {
	t.Helper()
	defer setupPressureTest(t, testBudget)()

	root := writeRandomFolder(t, totalBytes, fileSize)
	beaconPath := filepath.Join(root, "z_beacon.txt")
	if err := os.WriteFile(beaconPath, []byte(beacon+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := planSynthCorpus(t, root)

	ctx := t.Context()
	state, err := ensureFolderCorpusFresh(ctx, plan)
	if err != nil {
		t.Fatalf("ensureFolderCorpusFresh: %v", err)
	}
	if state != corpusSearchable {
		t.Fatalf("folder state=%d, want searchable", state)
	}
	if got := availableWeight(readSemaphore); got != testBudget {
		t.Fatalf("semaphore leak: got=%d want=%d", got, testBudget)
	}
	results, err := searchPlannedCorpusForTest(ctx, plan, beacon)
	if err != nil {
		t.Fatalf("post-index search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("beacon not found after indexing")
	}
	return plan
}

// TestEnsureFolderCorpusFresh_SparseFiles indexes sparse files
// (writeSparseFile). They put the same weight on the read budget as real
// bytes, with almost no disk space and read cost. So the test checks that the
// build does not wait forever on the read budget, with no dependency on real
// I/O time. A beacon search checks that the shards are searchable when the
// other files are mostly NUL bytes.
func TestEnsureFolderCorpusFresh_SparseFiles(t *testing.T) {
	const testBudget int64 = 4 * 1024 * 1024
	defer setupPressureTest(t, testBudget)()

	root := t.TempDir()
	const fileSize int64 = 1024 * 1024
	const totalFiles = 10
	for i := 0; i < totalFiles; i++ {
		writeSparseFile(t, root+"/"+testFileName("sparse", i), fileSize)
	}
	// The beacon is a normal file, so the index holds sparse and normal
	// files.
	const beacon = "SPARSE_BEACON_DEADCAFE"
	beaconPath := filepath.Join(root, "z_beacon.txt")
	if err := os.WriteFile(beaconPath, []byte(beacon+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	plan := planSynthCorpus(t, root)

	ctx := t.Context()
	if _, err := ensureFolderCorpusFresh(ctx, plan); err != nil {
		t.Fatalf("ensureFolderCorpusFresh: %v", err)
	}
	if got := availableWeight(readSemaphore); got != testBudget {
		t.Fatalf("semaphore leak: got=%d want=%d", got, testBudget)
	}
	results, err := searchPlannedCorpusForTest(ctx, plan, beacon)
	if err != nil {
		t.Fatalf("post-index search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("sparse beacon not found post-index; shards may be corrupt")
	}
}
