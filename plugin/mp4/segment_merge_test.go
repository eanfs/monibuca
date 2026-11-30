package plugin_mp4

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/ncruces/go-sqlite3/embed"
	"github.com/ncruces/go-sqlite3/gormlite"
	"gorm.io/gorm"
	"m7s.live/v5"
	"m7s.live/v5/pkg/config"
	"m7s.live/v5/pkg/storage"
)

// newSegmentMergeTestDB 建一个文件 sqlite 并迁移 record_streams。
func newSegmentMergeTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormlite.Open(filepath.Join(t.TempDir(), "records.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err = db.AutoMigrate(&m7s.RecordStream{}, &m7s.UploadTask{}); err != nil {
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
	// 窗口外：显式把入库时间（created_at）设到 since 之前；否则 gorm 会自动填当前
	// 时间，这条就不是「窗口外」了。
	if err := db.Create(&m7s.RecordStream{
		StreamPath: "cam/a", FilePath: "a/old.mp4", StorageType: "s3", Type: "mp4",
		StartTime: since.Add(-time.Hour), EndTime: since.Add(-59 * time.Minute),
		CreatedAt: since.Add(-time.Hour),
	}).Error; err != nil {
		t.Fatalf("insert a/old.mp4: %v", err)
	}
	insert("cam/b", "b/1.mp4", since.Add(time.Minute), since.Add(2*time.Minute)) // 别的流
	insert("cam/a", "a/pending.mp4", since.Add(5*time.Minute), time.Time{})      // 未定稿

	segs, err := collectMergeSegments(db, "cam/a", since, time.Time{}, 0)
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

// TestCollectMergeSegmentsKeepsFirstSegmentStartedBeforeSince 钉住首段不能因
// start_time 早于 since 被丢掉：录制任务启动与登记合并意图之间有几十毫秒的差。
func TestCollectMergeSegmentsKeepsFirstSegmentStartedBeforeSince(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	since := time.Now().Add(-time.Hour)
	segs := []m7s.RecordStream{
		{StreamPath: "cam/a", FilePath: "a/1.mp4", StorageType: "s3", Type: "mp4",
			StartTime: since.Add(-20 * time.Millisecond), EndTime: since.Add(time.Minute)},
		{StreamPath: "cam/a", FilePath: "a/2.mp4", StorageType: "s3", Type: "mp4",
			StartTime: since.Add(2 * time.Minute), EndTime: since.Add(3 * time.Minute)},
	}
	for i := range segs {
		if err := db.Create(&segs[i]).Error; err != nil {
			t.Fatalf("insert %s: %v", segs[i].FilePath, err)
		}
	}

	got, err := collectMergeSegments(db, "cam/a", since, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2 (首段不得因 start_time 早于 since 被丢弃)", len(got))
	}
	if got[0].FilePath != "a/1.mp4" || got[1].FilePath != "a/2.mp4" {
		t.Fatalf("order = %v", got)
	}
}

// TestCollectMergeSegmentsCreatedAtTolerance 钉住 created_at 的回看容差：首段
// created_at 恒 ≥ since（开片即入库），2s 只吸收时钟粒度；容差外必须排除——
// 放宽会跨过上一场会话的尾部段（FIX-3）。
func TestCollectMergeSegmentsCreatedAtTolerance(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	since := time.Now().Add(-time.Hour)
	insert := func(fp string, createdAt time.Time) {
		if err := db.Create(&m7s.RecordStream{
			StreamPath: "cam/a", FilePath: fp, StorageType: "s3", Type: "mp4",
			StartTime: since.Add(-time.Minute), EndTime: since.Add(time.Minute),
			CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("insert %s: %v", fp, err)
		}
	}
	insert("a/inside.mp4", since.Add(-time.Second))    // 容差内，保留
	insert("a/outside.mp4", since.Add(-5*time.Second)) // 容差外，排除

	segs, err := collectMergeSegments(db, "cam/a", since, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || segs[0].FilePath != "a/inside.mp4" {
		t.Fatalf("segs = %v, want only a/inside.mp4", segs)
	}
	if segmentLookbackSlack != 2*time.Second {
		t.Fatalf("segmentLookbackSlack = %v, want 2s", segmentLookbackSlack)
	}
}

// TestCollectMergeSegmentsCollectsOnlyProgressiveMP4 钉住合并范围收窄：只有
// progressive mp4 参与合并。fmp4 的 end_time 在录制过程中每 10s 推进，
// 即使 end_time > start_time 也不能当作定稿判据，必须整体排除。
func TestCollectMergeSegmentsCollectsOnlyProgressiveMP4(t *testing.T) {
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
	// 进行中/已推进进度的 fmp4：end_time > start_time 也不得被收集。
	insert("a/2.m4s", "fmp4", since.Add(3*time.Minute), since.Add(3*time.Minute+10*time.Second))
	insert("a/3.flv", "flv", since.Add(5*time.Minute), since.Add(6*time.Minute))

	segs, err := collectMergeSegments(db, "cam/a", since, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || segs[0].FilePath != "a/1.mp4" {
		t.Fatalf("segs = %v, want only a/1.mp4", segs)
	}
}

// TestCollectMergeSegmentsExcludesZeroDurationMP4 钉住恢复的 end_time > start_time
// 判据：progressive mp4 的零时长行（无样本也会写 end_time）不得进入合并集合，
// 否则会以空段喂给 ffmpeg（每场意图一条无谓告警）。
func TestCollectMergeSegmentsExcludesZeroDurationMP4(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	since := time.Now().Add(-time.Hour)
	start := since.Add(time.Minute)
	insert := func(fp string, s, e time.Time) {
		if err := db.Create(&m7s.RecordStream{
			StreamPath: "cam/a", FilePath: fp, StorageType: "s3", Type: "mp4",
			StartTime: s, EndTime: e,
		}).Error; err != nil {
			t.Fatalf("insert %s: %v", fp, err)
		}
	}
	insert("a/normal.mp4", start, start.Add(time.Minute))
	insert("a/zero.mp4", start.Add(2*time.Minute), start.Add(2*time.Minute)) // end_time == start_time

	segs, err := collectMergeSegments(db, "cam/a", since, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || segs[0].FilePath != "a/normal.mp4" {
		t.Fatalf("segs = %v, want only a/normal.mp4", segs)
	}
}

// TestCollectMergeSegmentsRespectsLimit limit>0 时只取 limit+1 行（多取一行供
// 调用方判断是否超限），limit<=0 不限——防止异常时间窗一次 materialize 上千行。
func TestCollectMergeSegmentsRespectsLimit(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	since := time.Now().Add(-time.Hour)
	for i := 0; i < 5; i++ {
		start := since.Add(time.Duration(i) * time.Minute)
		if err := db.Create(&m7s.RecordStream{
			StreamPath: "cam/a", FilePath: fmt.Sprintf("a/%d.mp4", i),
			StorageType: "s3", Type: "mp4",
			StartTime: start, EndTime: start.Add(30 * time.Second),
		}).Error; err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	limited, err := collectMergeSegments(db, "cam/a", since, time.Time{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 3 {
		t.Fatalf("limited len = %d, want 3 (limit+1)", len(limited))
	}

	all, err := collectMergeSegments(db, "cam/a", since, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 {
		t.Fatalf("unlimited len = %d, want 5", len(all))
	}
}

// TestCollectMergeSegmentsRespectsUntil 钉住段收集窗口的上界：until 是「本次录制
// 意图被删除的时刻」，必须用裸值（不加回看容差）。没有上界时，旧会话的待合并
// 条目会把下一场录制已定稿的段一并收集、拼进旧文件并删除它们的行与对象。
func TestCollectMergeSegmentsRespectsUntil(t *testing.T) {
	db := newSegmentMergeTestDB(t)
	since := time.Now().Add(-time.Hour)
	until := since.Add(10 * time.Minute)
	insert := func(fp string, createdAt time.Time) {
		if err := db.Create(&m7s.RecordStream{
			StreamPath: "cam/a", FilePath: fp, StorageType: "s3", Type: "mp4",
			StartTime: createdAt, EndTime: createdAt.Add(time.Minute), CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("insert %s: %v", fp, err)
		}
	}
	insert("a/before.mp4", since.Add(-time.Hour)) // 窗口下界之前
	insert("a/old.mp4", since.Add(time.Minute))   // 本会话
	insert("a/new.mp4", until.Add(time.Minute))   // 下一场会话（until 之后）

	segs, err := collectMergeSegments(db, "cam/a", since, until, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || segs[0].FilePath != "a/old.mp4" {
		t.Fatalf("segs = %v, want only a/old.mp4", segs)
	}

	// 零值 until = 无上界：下一场会话的段会进来（不校验窗口时就是跨会话合并）。
	all, err := collectMergeSegments(db, "cam/a", since, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].FilePath != "a/old.mp4" || all[1].FilePath != "a/new.mp4" {
		t.Fatalf("segs without until = %v, want [a/old.mp4 a/new.mp4]", all)
	}
}

// TestDefaultLocalStorageLocateWithinAllowsRecordPath 钉住 FIX-6 的默认部署：
// 未配置 storage.local 时 registry 隐式注入 "."（进程 cwd），本地合并/删除对
// 合法录像路径必须能解析成功（否则默认部署下每个合并都产生一条存储告警）。
func TestDefaultLocalStorageLocateWithinAllowsRecordPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	registry := storage.NewRegistry(nil)
	st, err := registry.GetOrCreate(string(storage.StorageTypeLocal))
	if err != nil {
		t.Fatalf("GetOrCreate(local): %v", err)
	}
	local, ok := st.(*storage.LocalStorage)
	if !ok {
		t.Fatalf("default local storage = %T, want *storage.LocalStorage", st)
	}
	if err := os.MkdirAll(filepath.Join(dir, "live"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "live", "a.mp4")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	base, rel, err := local.LocateWithin("live/a.mp4", 1)
	if err != nil {
		t.Fatalf("LocateWithin(valid record path) err = %v, want nil", err)
	}
	resolved, err := filepath.Abs(filepath.Join(base, rel))
	if err != nil {
		t.Fatalf("abs resolved path: %v", err)
	}
	if resolved != target {
		t.Fatalf("LocateWithin -> %q, want %q", resolved, target)
	}
}

func TestShouldMergeRequiresTwoConsistentSegments(t *testing.T) {
	mk := func(fp string) m7s.RecordStream {
		return m7s.RecordStream{FilePath: fp, StorageType: "s3", Type: "mp4", AudioCodec: "aac", VideoCodec: "h264"}
	}
	withType := func(s m7s.RecordStream, typ string) m7s.RecordStream {
		s.Type = typ
		return s
	}
	withStorage := func(s m7s.RecordStream, st string) m7s.RecordStream {
		s.StorageType = st
		return s
	}
	withAudio := func(s m7s.RecordStream, c string) m7s.RecordStream {
		s.AudioCodec = c
		return s
	}
	withVideo := func(s m7s.RecordStream, c string) m7s.RecordStream {
		s.VideoCodec = c
		return s
	}
	withLevel := func(s m7s.RecordStream, lvl string) m7s.RecordStream {
		s.RecordLevel = lvl
		return s
	}
	withNoCodecs := func(s m7s.RecordStream) m7s.RecordStream {
		s.AudioCodec = ""
		s.VideoCodec = ""
		return s
	}
	pureVideo := func(fp string) m7s.RecordStream { return withAudio(mk(fp), "") }
	audioOnly := func(fp string) m7s.RecordStream { return withVideo(mk(fp), "") }
	cases := []struct {
		name string
		segs []m7s.RecordStream
		want bool
	}{
		{"none", nil, false},
		{"single", []m7s.RecordStream{mk("a.mp4")}, false},
		{"two same", []m7s.RecordStream{mk("a.mp4"), mk("b.mp4")}, true},
		{"mixed storage", []m7s.RecordStream{mk("a.mp4"), withStorage(mk("b.mp4"), "local")}, false},
		{"empty storage", []m7s.RecordStream{withStorage(mk("a.mp4"), ""), withStorage(mk("b.mp4"), "")}, false},
		{"empty path", []m7s.RecordStream{{FilePath: "", StorageType: "s3", Type: "mp4", AudioCodec: "aac", VideoCodec: "h264"}, mk("b.mp4")}, false},
		{"fmp4 excluded", []m7s.RecordStream{mk("a.mp4"), withType(mk("b.mp4"), "fmp4")}, false},
		// 两条记录指向同一路径时，删除「其余段」会删掉刚合并好的首段文件。
		{"duplicate path", []m7s.RecordStream{mk("a.mp4"), mk("a.mp4")}, false},
		// 去重前必须规范化："./a.mp4" 与 "a.mp4" 是同一文件（删除侧会把两者
		// 解析成同一个 rel，若去重放行就会删掉刚合并的产物）。
		{"duplicate normalized path", []m7s.RecordStream{mk("./a.mp4"), mk("a.mp4")}, false},
		{"duplicate slash path", []m7s.RecordStream{mk("cam//a.mp4"), mk("cam/a.mp4")}, false},
		// A3 守卫：high 级事件录像、编码字段缺失/不一致、跨目录都不得合并。
		{"high event excluded", []m7s.RecordStream{mk("a.mp4"), withLevel(mk("b.mp4"), config.EventLevelHigh)}, false},
		// 纯视频（AudioCodec 为空）是现场主流的摄像头形态，只要每段一致就必须允许。
		{"pure video consistent", []m7s.RecordStream{pureVideo("a.mp4"), pureVideo("b.mp4")}, true},
		{"pure video codec mismatch", []m7s.RecordStream{pureVideo("a.mp4"), withVideo(pureVideo("b.mp4"), "h265")}, false},
		// 纯音频（VideoCodec 为空）同理允许。
		{"audio only consistent", []m7s.RecordStream{audioOnly("a.mp4"), audioOnly("b.mp4")}, true},
		// 一侧有值、另一侧为空 = 不一致（可能来自不同会话/设备）。
		{"audio present in one segment only", []m7s.RecordStream{mk("a.mp4"), pureVideo("b.mp4")}, false},
		// 两侧全空无法验证一致性，宁可跳过。
		{"all codec fields empty", []m7s.RecordStream{withNoCodecs(mk("a.mp4")), withNoCodecs(mk("b.mp4"))}, false},
		{"audio codec mismatch", []m7s.RecordStream{mk("a.mp4"), withAudio(mk("b.mp4"), "opus")}, false},
		{"video codec mismatch", []m7s.RecordStream{mk("a.mp4"), withVideo(mk("b.mp4"), "h265")}, false},
		{"different directories", []m7s.RecordStream{mk("cam/a.mp4"), mk("other/b.mp4")}, false},
	}
	for _, tc := range cases {
		if got := shouldMerge(tc.segs); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestRecordStreamIndexesMigrateWithEmbeddedEventModel 钉住 2026-11-26 真机
// 回归：EventRecordStream 嵌入了 RecordStream，若两处使用同一个**显式**索引名，
// SQLite（索引名全库唯一）会在第二张表上迁移失败，MP4 插件启动不起来。索引必须
// 用 GORM 自动命名（按表区分）；列类型必须是 varchar（MySQL 不能直接索引
// longtext，否则升级时 AutoMigrate 失败）。
func TestRecordStreamIndexesMigrateWithEmbeddedEventModel(t *testing.T) {
	db, err := gorm.Open(gormlite.Open(filepath.Join(t.TempDir(), "migrate.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.AutoMigrate(&m7s.RecordStream{}, &m7s.EventRecordStream{}); err != nil {
		t.Fatalf("AutoMigrate with embedded event model: %v", err)
	}
	if !db.Migrator().HasIndex(&m7s.RecordStream{}, "idx_record_streams_stream_path") {
		t.Fatal("record_streams has no stream_path index")
	}
	if !db.Migrator().HasIndex(&m7s.EventRecordStream{}, "idx_event_record_streams_stream_path") {
		t.Fatal("event_record_streams has no stream_path index")
	}
	cols, err := db.Migrator().ColumnTypes(&m7s.RecordStream{})
	if err != nil {
		t.Fatalf("column types: %v", err)
	}
	for _, col := range cols {
		if col.Name() != "stream_path" {
			continue
		}
		colType, _ := col.ColumnType()
		if !strings.Contains(strings.ToLower(colType), "varchar") {
			t.Fatalf("stream_path column type = %q, want varchar(255) (indexable on MySQL)", colType)
		}
		return
	}
	t.Fatal("stream_path column not found")
}
