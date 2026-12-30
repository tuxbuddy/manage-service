package dao

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func replayFixture(t *testing.T) (*gorm.DB, *MetricRepository) {
	t.Helper()
	g, repo := newMetricTestDB(t)
	if err := g.AutoMigrate(&model.MetricUploadReceipt{}, &model.MetricUploadReplayPage{}); err != nil {
		t.Fatal(err)
	}
	return g, repo
}

func savedReceipt(seed int, at time.Time, bucket byte) hostReceipt {
	hash := sha256.Sum256([]byte(fmt.Sprintf("receipt-%d", seed)))
	hash[0] = bucket
	return hostReceipt{Count: 3, At: at.Unix(), SHA: hex.EncodeToString(hash[:])}
}

func encodeReceipts(t *testing.T, items []hostReceipt) string {
	t.Helper()
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestReplayArchiveBoundaries(t *testing.T) {
	g, _ := replayFixture(t)
	one := time.Unix(1700000000, 0)
	oldest := savedReceipt(0, one, 0)
	other := savedReceipt(1, one, 255)
	current := savedReceipt(2, one, 0)
	check := func(id uint64, query hostReceipt, put *hostReceipt, when time.Time, wantHit, wantEvict bool) {
		t.Helper()
		hit, evicted, err := checkReplayPages(g, id, query, put, when)
		if err != nil || hit != wantHit || evicted != wantEvict {
			t.Fatalf("hit=%t evicted=%t err=%v", hit, evicted, err)
		}
	}
	// Migration of a displaced receipt must not refresh its original TTL.
	when := one.Add(time.Hour)
	check(7, other, &oldest, when, false, false)
	check(7, oldest, &current, one.Add(HostReceiptLifetime-time.Second), true, false)
	check(7, current, nil, when, false, false)
	check(8, oldest, nil, when, false, false)
	wrongCount := oldest
	wrongCount.Count++
	check(7, wrongCount, nil, when, false, false)
	check(7, oldest, nil, one.Add(HostReceiptLifetime), false, false)
	// Fill exactly one bucket. Only the oldest unexpired item in this
	// bucket may be dropped. Neither ordinary pruning nor hits count.
	items := make([]hostReceipt, HostReplayPerBucket)
	for i := range items {
		items[i] = savedReceipt(i+1, when, 255)
	}
	page := model.MetricUploadReplayPage{AgentID: 7, Bucket: 255, Recent: encodeReceipts(t, items)}
	if err := g.Create(&page).Error; err != nil {
		t.Fatal(err)
	}
	next := savedReceipt(-1, when, 255)
	check(7, items[0], &next, when, true, false)
	check(7, current, &next, when, false, true)
	check(7, items[0], nil, when, false, false)
	check(7, items[1], nil, when, true, false)
	check(7, next, nil, when, true, false)
	check(7, oldest, nil, when, true, false)
	fresh := savedReceipt(-2, when.Add(HostReceiptLifetime), 255)
	check(7, current, &fresh, when.Add(HostReceiptLifetime), false, false)
	if err := g.Take(&page).Error; err != nil || page.Recent != encodeReceipts(t, []hostReceipt{fresh}) {
		t.Fatalf("expired page %v %v", page, err)
	}
	for i := range items {
		items[i].At = math.MaxInt64
		items[i].Count = math.MaxInt
	}
	if n := len(encodeReceipts(t, items)); n > 65535 {
		t.Fatalf("MySQL TEXT overflow: %d", n)
	}
}

func TestReplayArchiveRejectsCorruptPage(t *testing.T) {
	g, _ := replayFixture(t)
	now := time.Now()
	candidate := savedReceipt(1, now, 42)
	invalid := candidate
	invalid.SHA = "zz" + candidate.SHA[2:]
	wrong := savedReceipt(1, now, 41)
	tooMany := make([]hostReceipt, HostReplayPerBucket+1)
	for i := range tooMany {
		tooMany[i] = savedReceipt(i, now, 42)
	}
	for i, bad := range []string{"null", "bad", encodeReceipts(t, []hostReceipt{invalid}), encodeReceipts(t, []hostReceipt{candidate, wrong}), encodeReceipts(t, tooMany)} {
		page := model.MetricUploadReplayPage{AgentID: uint64(i + 1), Bucket: 42, Recent: bad}
		if err := g.Create(&page).Error; err != nil {
			t.Fatal(err)
		}
		if hit, evicted, err := checkReplayPages(g, page.AgentID, candidate, nil, now); err == nil || hit || evicted {
			t.Fatalf("corrupt page %d was used", i)
		}
	}
}

func packet(id uint64, index int) ([]*model.MetricSample, [][sha256.Size]byte) {
	rows, marks := receiptRows(id, 3)
	for i, row := range rows {
		row.Value += float64(10 * index)
		marks[i] = sha256.Sum256([]byte(fmt.Sprintf("%d:%d", index, i)))
	}
	return rows, marks
}

func TestReplayArchiveRollsBackBothReceipts(t *testing.T) {
	g, repo := replayFixture(t)
	for i := range HostReceiptLimit {
		rows, marks := packet(9, i)
		if result, err := repo.InsertHostBatch(t.Context(), rows, marks, nil); err != nil || result != (HostBatchResult{}) {
			t.Fatalf("seed %d %+v %v", i, result, err)
		}
	}
	rows, marks := packet(9, HostReceiptLimit)
	if err := g.Exec("CREATE TRIGGER reject_tail BEFORE INSERT ON metric_samples BEGIN SELECT RAISE(ABORT,'stop'); END").Error; err != nil {
		t.Fatal(err)
	}
	_, err := repo.InsertHostBatch(t.Context(), rows, marks, nil)
	if err == nil {
		t.Fatal("expected failed batch")
	}
	if err := g.Exec("DROP TRIGGER reject_tail").Error; err != nil {
		t.Fatal(err)
	}
	fail := errors.New("external store unavailable")
	if result, err := repo.InsertHostBatch(t.Context(), rows, marks, func(context.Context, []*model.MetricSample) error { return fail }); !errors.Is(err, fail) || result != (HostBatchResult{}) {
		t.Fatalf("false receipt: %+v %v", result, err)
	}
	var n int64
	if err := g.Model(&model.MetricUploadReplayPage{}).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("rolled-back page %d %v", n, err)
	}
	first, keys := packet(9, 0)
	if r, err := repo.InsertHostBatch(t.Context(), first, keys, nil); err != nil || r.ArchiveHit || r.Duplicates != 3 {
		t.Fatalf("hot entry missing: %+v %v", r, err)
	}
	if r, err := repo.InsertHostBatch(t.Context(), rows, marks, nil); err != nil || r.Duplicates != 0 {
		t.Fatalf("recovery %+v %v", r, err)
	}
	if r, err := repo.InsertHostBatch(t.Context(), first, keys, nil); err != nil || !r.ArchiveHit || r.Duplicates != 3 {
		t.Fatalf("cold entry missing: %+v %v", r, err)
	}
}

func TestReplayArchiveAcrossUpgradeRestartAndReplicas(t *testing.T) {
	dsn := "file:" + filepath.Join(t.TempDir(), "replay.db") + "?_pragma=busy_timeout(3000)&_pragma=journal_mode(WAL)"
	g, err := openTestSQLite(t, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.AutoMigrate(&model.MetricUploadReceipt{}, &model.MetricSample{}); err != nil {
		t.Fatal(err)
	}
	recent := make([]hostReceipt, HostReceiptLimit)
	for i := range HostReceiptLimit {
		rows, marks := packet(3, i)
		if err := g.Create(&rows).Error; err != nil {
			t.Fatal(err)
		}
		recent[HostReceiptLimit-1-i] = hostReceipt{Count: 3, SHA: hex.EncodeToString(marks[2][:]), At: time.Now().Unix() - 120}
	}
	hot := model.MetricUploadReceipt{AgentID: 3, Recent: encodeReceipts(t, recent)}
	if err := g.Create(&hot).Error; err != nil {
		t.Fatal(err)
	}
	repo := &MetricRepository{db: g}
	rows, marks := packet(3, HostReceiptLimit)
	if r, err := repo.InsertHostBatch(t.Context(), rows, marks, nil); err == nil || r != (HostBatchResult{}) {
		t.Fatalf("missing migration succeeded: %+v %v", r, err)
	}
	if err := g.AutoMigrate(&model.MetricUploadReplayPage{}); err != nil {
		t.Fatal(err)
	}
	for i := HostReceiptLimit; i < 64; i++ {
		rows, marks := packet(3, i)
		if r, err := repo.InsertHostBatch(t.Context(), rows, marks, nil); err != nil || r.Duplicates != 0 {
			t.Fatalf("seed %d %+v %v", i, r, err)
		}
	}
	pool, err := g.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	var replicas []*MetricRepository
	for range 3 {
		g, err := openTestSQLite(t, dsn)
		if err != nil {
			t.Fatal(err)
		}
		replicas = append(replicas, &MetricRepository{db: g})
	}
	ready := make(chan struct{})
	var wg sync.WaitGroup
	for _, replica := range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ready
			for i := range 64 {
				rows, marks := packet(3, i)
				r, err := replica.InsertHostBatch(t.Context(), rows, marks, nil)
				if err != nil || r.Duplicates != 3 || r.ArchiveHit != (i < 64-HostReceiptLimit) || r.ArchiveEvicted {
					t.Errorf("retry %d %+v %v", i, r, err)
					return
				}
			}
		}()
	}
	close(ready)
	wg.Wait()
	var n int64
	if err := replicas[0].db.Model(&model.MetricSample{}).Count(&n).Error; err != nil || n != 64*3 {
		t.Fatalf("stored %d %v", n, err)
	}
	// No lookup against another agent, even with identical contents.
	first, keys := packet(4, 0)
	if r, err := replicas[1].InsertHostBatch(t.Context(), first, keys, nil); err != nil || r != (HostBatchResult{}) {
		t.Fatalf("agent 4 %+v %v", r, err)
	}
}

func TestReplayArchiveWinsOverShortHotPrefix(t *testing.T) {
	g, repo := replayFixture(t)
	rows, marks := packet(2, 0)
	for i := range HostReceiptLimit + 1 {
		batch, hashes := packet(2, i)
		if _, err := repo.InsertHostBatch(t.Context(), batch, hashes, nil); err != nil {
			t.Fatal(err)
		}
	}
	if r, err := repo.InsertHostBatch(t.Context(), rows[:2], marks[:2], nil); err != nil || r.Duplicates != 0 {
		t.Fatalf("short %+v %v", r, err)
	}
	if r, err := repo.InsertHostBatch(t.Context(), rows, marks, nil); err != nil || r.Duplicates != 3 || !r.ArchiveHit {
		t.Fatalf("full %+v %v", r, err)
	}
	var n int64
	if err := g.Model(&model.MetricSample{}).Count(&n).Error; err != nil || n != (HostReceiptLimit+1)*3+2 {
		t.Fatalf("stored %d %v", n, err)
	}
}
