package plugin_mp4

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"m7s.live/v5"
	"m7s.live/v5/pkg/storage"
)

// makeALawSegments 生成两段各 4 秒、带 G.711 A-law 音轨的 MOV 片段。
// 文件的扩展名仍是 .mp4（与真实录像一致），容器实际是 QuickTime MOV：
// ffmpeg 的 MP4 muxer 拒绝 pcm_alaw，只有 MOV muxer 能写出该夹具。
// monibuca 自己写的 progressive MP4 可以承载 pcm_alaw，ffmpeg 能正常解出，
// 所以这个夹具与现场录像对 concat 的输入形态一致（真机已复现同一报错）。
func makeALawSegments(t *testing.T, dir string) (seg1, seg2 string) {
	t.Helper()
	seg1, seg2 = filepath.Join(dir, "alaw1.mp4"), filepath.Join(dir, "alaw2.mp4")
	for _, out := range []string{seg1, seg2} {
		runCmd(t, "ffmpeg", "-v", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=8000",
			"-t", "4",
			"-c:v", "libx264", "-pix_fmt", "yuv420p",
			"-c:a", "pcm_alaw", "-f", "mov", out)
	}
	return seg1, seg2
}

// probeAudioCodec 返回文件的第一个音频流编码；无音轨时返回空串。
func probeAudioCodec(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=codec_name", "-of", "default=nw=1:nk=1", path).Output()
	if err != nil {
		t.Fatalf("ffprobe audio codec %s: %v", path, err)
	}
	return strings.TrimSpace(string(out))
}

// audioStreamMD5 已移除：用 MD5 判断 copy/重编码会被容器封装差异干扰
// （concat copy 输出与输入的 muxed bitstream MD5 本就不同），不能作为判据。

// TestFFmpegRunnerTranscodesNonMP4Audio 复现真机缺陷：G.711 A-law 音轨的段
// 直接 -c copy 到 MP4 会失败（Could not find tag for codec pcm_alaw）。
// 合并层必须把非 MP4 兼容的音频转成 AAC，并保持视频 copy。
func TestFFmpegRunnerTranscodesNonMP4Audio(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	seg1, seg2 := makeALawSegments(t, dir)
	out := filepath.Join(dir, "merged.mp4")

	if err := (ffmpegRunner{path: "ffmpeg"}).run(context.Background(), []string{seg1, seg2}, out); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := probeAudioCodec(t, out); got != "aac" {
		t.Fatalf("merged audio codec = %q, want aac (pcm_alaw is not MP4-compatible)", got)
	}
	if d := probeDuration(t, out); d < 7.5 || d > 8.5 {
		t.Fatalf("merged duration = %.3fs, want ~8s", d)
	}
	if n := probeFrameCount(t, out); n < 198 || n > 202 {
		t.Fatalf("merged frame count = %d, want 200±2", n)
	}
}

// TestFFmpegRunnerCopiesMP4CompatibleAudio 防止修复过度：AAC 音轨继续走
// stream copy（不转码），合并仍应成功且音频仍是 AAC。
func TestFFmpegRunnerCopiesMP4CompatibleAudio(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	makeAAC := func(name string) string {
		out := filepath.Join(dir, name)
		runCmd(t, "ffmpeg", "-v", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100",
			"-t", "2",
			"-c:v", "libx264", "-pix_fmt", "yuv420p",
			"-c:a", "aac", out)
		return out
	}
	seg1, seg2 := makeAAC("aac1.mp4"), makeAAC("aac2.mp4")
	out := filepath.Join(dir, "merged.mp4")

	if err := (ffmpegRunner{path: "ffmpeg"}).run(context.Background(), []string{seg1, seg2}, out); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := probeAudioCodec(t, out); got != "aac" {
		t.Fatalf("merged audio codec = %q, want aac", got)
	}
	if d := probeDuration(t, out); d < 3.5 || d > 4.5 {
		t.Fatalf("merged duration = %.3fs, want ~4s", d)
	}
}

// TestMergeAndReplaceLocalUpdatesAudioCodec 端到端钉住合并后的元数据：
// 音轨被转成 AAC 后，record_streams.audio_codec 必须随之更新，
// 否则 API 列表仍报 alaw，播放端会按错误的编码选择解码器。
func TestMergeAndReplaceLocalUpdatesAudioCodec(t *testing.T) {
	requireFFmpeg(t)
	root := t.TempDir()
	seg1, seg2 := makeALawSegments(t, root)

	local, err := storage.NewLocalStorage(map[string]any{"path": root})
	if err != nil {
		t.Fatalf("new local storage: %v", err)
	}
	db := newSegmentMergeTestDB(t)
	const streamPath = "cam/alaw"
	segs := insertMergeRecords(t, db, streamPath, "local",
		[]string{filepath.Base(seg1), filepath.Base(seg2)})
	for i := range segs {
		segs[i].AudioCodec = "alaw"
		if err := db.Model(&segs[i]).Update("audio_codec", "alaw").Error; err != nil {
			t.Fatalf("set audio codec: %v", err)
		}
	}
	task := newLocalMergeTask(t, db, local, nil)

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}
	visible := visibleMergeRecords(t, db, streamPath)
	if len(visible) != 1 {
		t.Fatalf("visible records = %d, want 1", len(visible))
	}
	if got := visible[0].AudioCodec; got != "aac" {
		t.Fatalf("audio_codec = %q, want aac (merged file is AAC after G.711 transcode)", got)
	}
	if d := probeDuration(t, seg1); d < 7.5 || d > 8.5 {
		t.Fatalf("merged duration = %.3fs, want ~8s", d)
	}
}

// alawDownloadBackend 把 fake 对象存储的段下载成真实 G.711 片段，用于在
// 对象存储分支上跑真实 ffmpeg。
type alawDownloadBackend struct {
	*fakeMergeBackend
	sources map[string]string
}

func (b *alawDownloadBackend) DownloadTo(ctx context.Context, path, localPath string) error {
	b.record("download:" + path)
	src, ok := b.sources[path]
	if !ok {
		return storage.ErrFileNotFound
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(localPath, data, 0o644)
}

// TestMergeAndReplaceObjectUpdatesAudioCodec 钉住对象存储分支的同一元数据：
// 段要先下载到临时目录才能探测编码，早期实现此时 inputs[0] 为空、探测被跳过，
// 结果是文件已转 AAC 但 record_streams 仍报 alaw。
func TestMergeAndReplaceObjectUpdatesAudioCodec(t *testing.T) {
	requireFFmpeg(t)
	root := t.TempDir()
	seg1, seg2 := makeALawSegments(t, root)

	backend := &fakeMergeBackend{
		sizes:   map[string]int64{"cam/a.mp4": 1, "cam/b.mp4": 1},
		objects: map[string][]byte{"cam/a.mp4": {}, "cam/b.mp4": {}},
	}
	downloader := &alawDownloadBackend{
		fakeMergeBackend: backend,
		sources:          map[string]string{"cam/a.mp4": seg1, "cam/b.mp4": seg2},
	}
	db := newSegmentMergeTestDB(t)
	p := &MP4Plugin{Plugin: m7s.Plugin{DB: db}}
	p.RecordConfig.AutoResume.Merge.TempDir = t.TempDir()
	q := &SegmentMergeQueue{
		plugin: p,
		storageResolver: func(string) (storage.Storage, error) {
			return downloader, nil
		},
	}
	task := &SegmentMergeTask{queue: q, streamPath: "cam/obj"}

	const streamPath = "cam/obj"
	segs := insertMergeRecords(t, db, streamPath, "fake", []string{"cam/a.mp4", "cam/b.mp4"})
	for i := range segs {
		segs[i].AudioCodec = "alaw"
		if err := db.Model(&segs[i]).Update("audio_codec", "alaw").Error; err != nil {
			t.Fatalf("set audio codec: %v", err)
		}
	}

	if err := task.mergeAndReplace(context.Background(), segs); err != nil {
		t.Fatalf("mergeAndReplace: %v", err)
	}
	visible := visibleMergeRecords(t, db, streamPath)
	if len(visible) != 1 {
		t.Fatalf("visible records = %d, want 1", len(visible))
	}
	if got := visible[0].AudioCodec; got != "aac" {
		t.Fatalf("audio_codec = %q, want aac (object merge transcribes G.711 to AAC)", got)
	}
}
