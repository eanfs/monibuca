package plugin_mp4

import (
	"path/filepath"
	"testing"
	"time"

	_ "github.com/ncruces/go-sqlite3/embed"
	"github.com/ncruces/go-sqlite3/gormlite"
	"gorm.io/gorm"
	"m7s.live/v5"
)

// newSegmentMergeTestDB 建一个文件 sqlite 并迁移 record_streams。
func newSegmentMergeTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormlite.Open(filepath.Join(t.TempDir(), "records.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err = db.AutoMigrate(&m7s.RecordStream{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestCollectMergeSegmentsFiltersWindowAndStream(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	since := time.Now().Add(-time.Hour)
	insert := func(sp, fp string, start time.Time, end time.Time) {
		if err := db.Create(&m7s.RecordStream{
			StreamPath: sp, FilePath: fp, StorageType: "s3", Type: "mp4",
			StartTime: start, EndTime: end,
		}).Error; err != nil {
			t.Fatalf("insert %s: %v", fp, err)
		}
	}
	insert("cam/a", "a/1.mp4", since.Add(time.Minute), since.Add(2*time.Minute))
	insert("cam/a", "a/2.mp4", since.Add(3*time.Minute), since.Add(4*time.Minute))
	insert("cam/a", "a/old.mp4", since.Add(-time.Hour), since.Add(-59*time.Minute)) // 窗口外
	insert("cam/b", "b/1.mp4", since.Add(time.Minute), since.Add(2*time.Minute))    // 别的流
	insert("cam/a", "a/pending.mp4", since.Add(5*time.Minute), time.Time{})         // 未定稿

	segs, err := collectMergeSegments(db, "cam/a", since)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 2 {
		t.Fatalf("len = %d, want 2", len(segs))
	}
	if segs[0].FilePath != "a/1.mp4" || segs[1].FilePath != "a/2.mp4" {
		t.Fatalf("order = %v", segs)
	}
}

func TestCollectMergeSegmentsIncludesFMP4AndExcludesOtherTypes(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	since := time.Now().Add(-time.Hour)
	insert := func(fp, recordType string, start time.Time, end time.Time) {
		if err := db.Create(&m7s.RecordStream{
			StreamPath: "cam/a", FilePath: fp, StorageType: "s3", Type: recordType,
			StartTime: start, EndTime: end,
		}).Error; err != nil {
			t.Fatalf("insert %s: %v", fp, err)
		}
	}
	insert("a/1.mp4", "mp4", since.Add(time.Minute), since.Add(2*time.Minute))
	insert("a/2.m4s", "fmp4", since.Add(3*time.Minute), since.Add(4*time.Minute))
	insert("a/3.flv", "flv", since.Add(5*time.Minute), since.Add(6*time.Minute))

	segs, err := collectMergeSegments(db, "cam/a", since)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 2 {
		t.Fatalf("len = %d, want 2", len(segs))
	}
	if segs[0].Type != "mp4" || segs[1].Type != "fmp4" {
		t.Fatalf("types = %q, %q, want mp4, fmp4", segs[0].Type, segs[1].Type)
	}
}

func TestShouldMergeRequiresTwoConsistentSegments(t *testing.T) {
	mk := func(fp, st string) m7s.RecordStream { return m7s.RecordStream{FilePath: fp, StorageType: st} }
	cases := []struct {
		name string
		segs []m7s.RecordStream
		want bool
	}{
		{"none", nil, false},
		{"single", []m7s.RecordStream{mk("a.mp4", "s3")}, false},
		{"two same", []m7s.RecordStream{mk("a.mp4", "s3"), mk("b.mp4", "s3")}, true},
		{"mixed storage", []m7s.RecordStream{mk("a.mp4", "s3"), mk("b.mp4", "local")}, false},
		{"empty storage", []m7s.RecordStream{mk("a.mp4", ""), mk("b.mp4", "")}, false},
		{"empty path", []m7s.RecordStream{mk("", "s3"), mk("b.mp4", "s3")}, false},
	}
	for _, tc := range cases {
		if got := shouldMerge(tc.segs); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
