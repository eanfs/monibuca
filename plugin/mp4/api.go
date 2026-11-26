package plugin_mp4

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	task "github.com/eanfs/gotask"
	"github.com/mcuadros/go-defaults"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	m7s "m7s.live/v5"
	"m7s.live/v5/pb"
	"m7s.live/v5/pkg"
	"m7s.live/v5/pkg/config"
	"m7s.live/v5/pkg/storage"
	"m7s.live/v5/pkg/util"
	mp4pb "m7s.live/v5/plugin/mp4/pb"
	mp4 "m7s.live/v5/plugin/mp4/pkg"
	"m7s.live/v5/plugin/mp4/pkg/box"
)

// parseDurationWithDefault 解析时长字符串，支持纯数字（默认单位秒）或带单位格式（如 "60s"、"1m"）
func parseDurationWithDefault(s string) (time.Duration, error) {
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		// 纯数字，默认单位为秒
		seconds, _ := strconv.ParseFloat(s, 64)
		return time.Duration(seconds * float64(time.Second)), nil
	}
	return time.ParseDuration(s)
}

type ContentPart struct {
	file   storage.File
	Start  int64
	Size   int
	boxies []box.IBox
}

func (c *ContentPart) Read(p []byte) (n int, err error) {
	return c.file.Read(p)
}

func (c *ContentPart) Seek(offset int64, whence int) (int64, error) {
	return c.file.Seek(offset, whence)
}

func (c *ContentPart) Close() error {
	return c.file.Close()
}

func (p *MP4Plugin) redirectToStorageURL(st storage.Storage, storageType, objectKey string, w http.ResponseWriter, r *http.Request) error {
	url, err := st.GetURL(r.Context(), objectKey)
	if err != nil {
		return err
	}
	p.Info("redirect to storage URL", "storageType", storageType)
	http.Redirect(w, r, url, http.StatusFound)
	return nil
}

type recordStorageResolver func(string) (storage.Storage, error)

type storageLevelFileOpener interface {
	OpenFileFromStorageLevel(context.Context, string, int) (storage.File, error)
}

// normalizeMP4RecordType REQ-MP4-002：校验并规范化容器格式，空值默认 mp4
func normalizeMP4RecordType(t string) (string, error) {
	t = strings.ToLower(strings.TrimSpace(t))
	switch t {
	case "", "mp4":
		return "mp4", nil
	case "fmp4":
		return "fmp4", nil
	default:
		return "", fmt.Errorf("unsupported record type %q, expect mp4 or fmp4", t)
	}
}

func (p *MP4Plugin) downloadSingleFile(stream *m7s.RecordStream, flag mp4.Flag, w http.ResponseWriter, r *http.Request) {
	p.downloadSingleFileWithResolver(p.Server.GetStorageForType, *stream, flag, w, r)
}

func (p *MP4Plugin) downloadSingleFileWithResolver(resolve recordStorageResolver, stream m7s.RecordStream, flag mp4.Flag, w http.ResponseWriter, r *http.Request) {
	// 获取文件（本地或远程）
	var file storage.File
	var err error

	// 最高优先级：如果 FilePath 是 HTTP/HTTPS URL，直接读取
	if strings.HasPrefix(stream.FilePath, "http://") || strings.HasPrefix(stream.FilePath, "https://") {
		if flag == 0 {
			// 普通 MP4：重定向到 URL，让客户端直接从源获取
			p.Info("redirecting to http URL", "url", stream.FilePath)
			http.Redirect(w, r, stream.FilePath, http.StatusFound)
			return
		}
		// fMP4：下载文件到临时文件后处理
		resp, err := http.Get(stream.FilePath)
		if err != nil {
			http.Error(w, fmt.Sprintf("failed to download file: %v", err), http.StatusInternalServerError)
			p.Error("failed to download file from URL", "err", err, "url", stream.FilePath)
			return
		}
		defer resp.Body.Close()

		// 创建临时文件
		tmpFile, err := os.CreateTemp("", "mp4-*.tmp")
		if err != nil {
			http.Error(w, fmt.Sprintf("failed to create temp file: %v", err), http.StatusInternalServerError)
			p.Error("failed to create temp file", "err", err)
			return
		}
		tmpPath := tmpFile.Name()

		// 复制内容到临时文件
		_, err = io.Copy(tmpFile, resp.Body)
		tmpFile.Close()
		if err != nil {
			os.Remove(tmpPath)
			http.Error(w, fmt.Sprintf("failed to save downloaded file: %v", err), http.StatusInternalServerError)
			p.Error("failed to save downloaded file", "err", err)
			return
		}

		// 打开临时文件进行 fMP4 转换
		tmpFile, err = os.Open(tmpPath)
		if err == nil {
			file = &storage.LocalFile{File: tmpFile}
		}
		if err != nil {
			os.Remove(tmpPath)
			http.Error(w, fmt.Sprintf("failed to open downloaded file: %v", err), http.StatusInternalServerError)
			p.Error("failed to open downloaded file", "err", err)
			return
		}
		defer func() {
			file.Close()
			os.Remove(tmpPath)
		}()
		p.Info("reading downloaded file for fmp4 conversion from URL", "url", stream.FilePath)
		// 继续执行 fMP4 转换处理
	} else if filepath.IsAbs(stream.FilePath) {
		if flag == 0 {
			// 普通 MP4：直接 ServeFile
			http.ServeFile(w, r, stream.FilePath)
			return
		}
		// fMP4：直接打开文件
		if osFile, osErr := os.Open(stream.FilePath); osErr != nil {
			http.Error(w, fmt.Sprintf("failed to open file: %v", osErr), http.StatusInternalServerError)
			p.Error("failed to open file", "err", osErr, "path", stream.FilePath)
			return
		} else {
			file = &storage.LocalFile{File: osFile}
		}
		defer file.Close()
		p.Info("reading file for fmp4 conversion from absolute path", "path", stream.FilePath)
		// 继续执行 fMP4 转换处理
	} else {
		// 相对路径：按录像持久化的存储类型解析后端。
		st, resolveErr := resolve(stream.StorageType)
		isLocalStorage := stream.StorageType == "" || stream.StorageType == string(storage.StorageTypeLocal)
		if resolveErr != nil {
			p.Error("resolve record storage failed", "storageType", stream.StorageType, "error", m7s.StorageErrorSummary(resolveErr))
			http.Error(w, "record storage is temporarily unavailable", http.StatusServiceUnavailable)
			return
		}

		if flag == 0 {
			if isLocalStorage {
				localStorage, ok := st.(*storage.LocalStorage)
				if !ok {
					p.Error("resolved local record storage has unexpected backend", "storageType", stream.StorageType)
					http.Error(w, "record storage is temporarily unavailable", http.StatusServiceUnavailable)
					return
				}
				http.ServeFile(w, r, localStorage.GetFullPath(stream.FilePath, stream.StorageLevel))
			} else if err := p.redirectToStorageURL(st, stream.StorageType, stream.FilePath, w, r); err != nil {
				http.Error(w, "failed to get storage URL", http.StatusInternalServerError)
				p.Error("failed to get storage URL", "storageType", stream.StorageType, "error", m7s.StorageErrorSummary(err))
			}
			return
		}

		if isLocalStorage {
			localStorage, ok := st.(*storage.LocalStorage)
			if !ok {
				p.Error("resolved local record storage has unexpected backend", "storageType", stream.StorageType)
				http.Error(w, "record storage is temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			file, err = localStorage.OpenFileFromStorageLevel(p, stream.FilePath, stream.StorageLevel)
		} else {
			file, err = st.OpenFile(r.Context(), stream.FilePath)
		}
		if err != nil {
			http.Error(w, "failed to open record file", http.StatusInternalServerError)
			p.Error("failed to open record file",
				"storageType", stream.StorageType,
				"path", stream.FilePath,
				"error", m7s.StorageErrorSummary(err))
			return
		}
		defer file.Close()
		p.Info("reading file for fmp4 conversion", "storageType", stream.StorageType, "path", stream.FilePath)
	}

	// fmp4 转换处理（本地和远程文件统一处理）
	if flag == mp4.FLAG_FRAGMENT {
		p.Info("converting to fmp4", "file", file.Name())
		demuxer := mp4.NewDemuxer(file)
		err = demuxer.Demux()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var trackMap = make(map[box.MP4_CODEC_TYPE]*mp4.Track)
		muxer := mp4.NewMuxer(mp4.FLAG_FRAGMENT)
		for _, track := range demuxer.Tracks {
			t := muxer.AddTrack(track.Cid)
			t.ICodecCtx = track.ICodecCtx
			trackMap[track.Cid] = t
		}
		moov := muxer.MakeMoov()
		var parts []*ContentPart
		var part *ContentPart
		for track, sample := range demuxer.RangeSample {
			if part == nil {
				part = &ContentPart{
					file:  file,
					Start: sample.Offset,
				}
				parts = append(parts, part)
			}
			fixSample := *sample
			part.Seek(sample.Offset, io.SeekStart)
			fixSample.Buffers = net.Buffers{make([]byte, sample.Size)}
			part.Read(fixSample.Buffers[0])
			moof, mdat := muxer.CreateFlagment(trackMap[track.Cid], fixSample)
			if moof != nil {
				part.boxies = append(part.boxies, moof, mdat)
				part.Size += int(moof.Size() + mdat.Size())
			}
		}
		var children []box.IBox
		var totalSize uint64
		ftyp := muxer.CreateFTYPBox()
		children = append(children, ftyp, moov)
		totalSize += uint64(ftyp.Size() + moov.Size())
		for _, part := range parts {
			totalSize += uint64(part.Size)
			children = append(children, part.boxies...)
			part.Close()
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", totalSize))
		_, err = box.WriteTo(w, children...)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
}

// download 处理 MP4 文件下载请求
// 支持两种模式：
// 1. 单个文件下载：通过 id 参数指定特定的录制文件
// 2. 时间范围合并下载：根据时间范围合并多个录制文件
func (p *MP4Plugin) download(w http.ResponseWriter, r *http.Request) {
	// 检查数据库连接
	if p.DB == nil {
		http.Error(w, pkg.ErrNoDB.Error(), http.StatusInternalServerError)
		return
	}

	// 设置响应头为 MP4 视频格式
	w.Header().Set("Content-Type", "video/mp4")

	// 从路径中提取流路径，并检查是否为分片格式
	streamPath := r.PathValue("streamPath")
	var flag mp4.Flag
	if strings.HasSuffix(streamPath, ".fmp4") {
		// 分片 MP4 格式
		flag = mp4.FLAG_FRAGMENT
		streamPath = strings.TrimSuffix(streamPath, ".fmp4")
	} else {
		// 常规 MP4 格式
		streamPath = strings.TrimSuffix(streamPath, ".mp4")
	}

	// cluster 302 兜底:若本节点不持有该流的录像,重定向到 origin 节点。
	if hook := DownloadHook; hook != nil {
		if target, ok := hook(streamPath); ok && target != "" {
			redirectURL := target + r.URL.Path
			if r.URL.RawQuery != "" {
				redirectURL += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, redirectURL, http.StatusFound)
			return
		}
	}

	query := r.URL.Query()
	var streams []m7s.RecordStream

	// 处理单个文件下载请求
	if id := query.Get("id"); id != "" {
		// 设置下载文件名
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s_%s.mp4", streamPath, id))

		// 从数据库查询指定 ID 的录制记录
		p.DB.Find(&streams, "id=? AND stream_path=?", id, streamPath)
		if len(streams) == 0 {
			http.Error(w, "record not found", http.StatusNotFound)
			return
		}

		// 下载单个文件
		p.downloadSingleFile(&streams[0], flag, w, r)
		return
	}

	// 处理时间范围合并下载请求

	// 解析时间范围参数
	startTime, endTime, err := util.TimeRangeQueryParse(query)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	p.Info("download", "streamPath", streamPath, "start", startTime, "end", endTime)

	// 设置合并下载的文件名，包含时间范围
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s_%s_%s.mp4", streamPath, startTime.Format("20060102150405"), endTime.Format("20060102150405")))

	// Confirmed via 寸止: REQ-MP4-001 — download 同时匹配 mp4 / fmp4
	p.DB.Where("type IN ? AND end_time>? AND start_time<? AND stream_path=?", []string{"mp4", "fmp4"}, startTime, endTime, streamPath).Find(&streams)

	p.downloadRangeWithResolver(p.Server.GetStorageForType, streams, startTime, endTime, flag, w, r)
}

func (p *MP4Plugin) downloadRangeWithResolver(resolve recordStorageResolver, streams []m7s.RecordStream, startTime, endTime time.Time, flag mp4.Flag, w http.ResponseWriter, r *http.Request) {
	// 创建 MP4 混合器
	muxer := mp4.NewMuxer(flag)
	ftyp := muxer.CreateFTYPBox()
	n := ftyp.Size()
	muxer.CurrentOffset = int64(n)

	// 初始化变量
	var err error
	var lastTs, tsOffset int64                               // 时间戳偏移量，用于合并多个文件时保持时间连续性
	var parts []*ContentPart                                 // 内容片段列表
	sampleOffset := muxer.CurrentOffset + mp4.BeforeMdatData // 样本数据偏移量
	mdatOffset := sampleOffset                               // 媒体数据偏移量
	var audioTrack, videoTrack *mp4.Track                    // 音频和视频轨道
	var moov box.IBox                                        // MOOV box，包含元数据
	var tmpFiles []string                                    // 临时文件列表，用于清理
	defer func() {
		for _, tmpPath := range tmpFiles {
			os.Remove(tmpPath)
		}
	}()
	var openedFiles []storage.File
	defer func() {
		for index, openedFile := range openedFiles {
			if closeErr := openedFile.Close(); closeErr != nil {
				p.Error("close range download file failed", "index", index, "error", m7s.StorageErrorSummary(closeErr))
			}
		}
	}()
	streamCount := len(streams) // 流的总数

	// Track ExtraData history for each track
	// 轨道额外数据历史记录，用于处理编码参数变化的情况
	type TrackHistory struct {
		Track     *mp4.Track
		ExtraData []byte
	}
	var audioHistory, videoHistory []TrackHistory

	// 添加音频轨道的函数
	addAudioTrack := func(track *mp4.Track) {
		t := muxer.AddTrack(track.Cid)
		t.ICodecCtx = track.ICodecCtx
		// 如果之前有音频轨道，继承其样本列表
		if len(audioHistory) > 0 {
			t.Samplelist = audioHistory[len(audioHistory)-1].Track.Samplelist
		}
		audioTrack = t
		audioHistory = append(audioHistory, TrackHistory{Track: t, ExtraData: track.GetRecord()})
	}

	// 添加视频轨道的函数
	addVideoTrack := func(track *mp4.Track) {
		t := muxer.AddTrack(track.Cid)
		t.ICodecCtx = track.ICodecCtx
		// 如果之前有视频轨道，继承其样本列表
		if len(videoHistory) > 0 {
			t.Samplelist = videoHistory[len(videoHistory)-1].Track.Samplelist
		}
		videoTrack = t
		videoHistory = append(videoHistory, TrackHistory{Track: t, ExtraData: track.GetRecord()})
	}

	// 智能添加轨道的函数，处理编码参数变化
	addTrack := func(track *mp4.Track) {
		var lastAudioTrack, lastVideoTrack *TrackHistory
		if len(audioHistory) > 0 {
			lastAudioTrack = &audioHistory[len(audioHistory)-1]
		}
		if len(videoHistory) > 0 {
			lastVideoTrack = &videoHistory[len(videoHistory)-1]
		}

		trackExtraData := track.GetRecord()
		if track.Cid.IsAudio() {
			if lastAudioTrack == nil {
				// 首次添加音频轨道
				addAudioTrack(track)
			} else if !bytes.Equal(lastAudioTrack.ExtraData, trackExtraData) {
				// 音频编码参数发生变化，不再创建新轨道，直接重用最后一个轨道
				audioTrack = lastAudioTrack.Track
				audioTrack.Samplelist = lastAudioTrack.Track.Samplelist
			}
		} else if track.Cid.IsVideo() {
			if lastVideoTrack == nil {
				// 首次添加视频轨道
				addVideoTrack(track)
			} else if !bytes.Equal(lastVideoTrack.ExtraData, trackExtraData) {
				// 视频编码参数发生变化，不再创建新轨道，直接重用最后一个轨道
				videoTrack = lastVideoTrack.Track
				videoTrack.Samplelist = lastVideoTrack.Track.Samplelist
			}
		}
	}

	// 遍历处理每个录制文件
	for i, stream := range streams {
		tsOffset = lastTs // 设置时间戳偏移
		var file storage.File

		// 打开录制文件（与 downloadSingleFile 保持一致的存储路径解析逻辑）
		if strings.HasPrefix(stream.FilePath, "http://") || strings.HasPrefix(stream.FilePath, "https://") {
			// HTTP/HTTPS URL：下载到临时文件后处理
			resp, httpErr := http.Get(stream.FilePath)
			if httpErr != nil {
				p.Error("failed to download file from URL", "err", httpErr, "url", stream.FilePath)
				return
			}
			tmpFile, httpErr := os.CreateTemp("", "mp4-*.tmp")
			if httpErr != nil {
				resp.Body.Close()
				p.Error("failed to create temp file", "err", httpErr)
				return
			}
			tmpPath := tmpFile.Name()
			tmpFiles = append(tmpFiles, tmpPath)
			_, httpErr = io.Copy(tmpFile, resp.Body)
			resp.Body.Close()
			tmpFile.Close()
			if httpErr != nil {
				p.Error("failed to save downloaded file", "err", httpErr)
				return
			}
			osFile, openErr := os.Open(tmpPath)
			if openErr != nil {
				err = openErr
				p.Error("failed to open downloaded temp file", "err", err)
				return
			}
			file = &storage.LocalFile{File: osFile}
		} else if filepath.IsAbs(stream.FilePath) {
			// 绝对路径：直接打开文件
			osFile, openErr := os.Open(stream.FilePath)
			if openErr != nil {
				err = openErr
				p.Error("failed to open file", "err", err, "path", stream.FilePath)
				return
			}
			file = &storage.LocalFile{File: osFile}
		} else {
			// 相对路径：按录像持久化的存储类型解析后端。
			st, resolveErr := resolve(stream.StorageType)
			if resolveErr != nil {
				p.Error("resolve record storage failed", "storageType", stream.StorageType, "error", m7s.StorageErrorSummary(resolveErr))
				http.Error(w, "record storage is temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			isLocalStorage := stream.StorageType == "" || stream.StorageType == string(storage.StorageTypeLocal)
			if isLocalStorage {
				localStorage, ok := st.(storageLevelFileOpener)
				if !ok {
					p.Error("resolved local record storage has unexpected backend", "storageType", stream.StorageType)
					http.Error(w, "record storage is temporarily unavailable", http.StatusServiceUnavailable)
					return
				}
				file, err = localStorage.OpenFileFromStorageLevel(r.Context(), stream.FilePath, stream.StorageLevel)
			} else {
				file, err = st.OpenFile(r.Context(), stream.FilePath)
			}
			if err != nil {
				p.Error("failed to open file from storage", "storageType", stream.StorageType, "path", stream.FilePath, "error", m7s.StorageErrorSummary(err))
				return
			}
		}
		openedFiles = append(openedFiles, file)

		// 创建解复用器并解析文件
		demuxer := mp4.NewDemuxer(file)
		err = demuxer.Demux()
		if err != nil {
			return
		}

		//trackCount := len(demuxer.Tracks)

		// 处理轨道信息
		if i == 0 || flag == mp4.FLAG_FRAGMENT {
			// 第一个文件或分片模式，添加所有轨道
			for _, track := range demuxer.Tracks {
				addTrack(track)
			}
		}

		// 处理开始时间偏移（仅第一个文件）
		if i == 0 {
			startTimestamp := startTime.Sub(stream.StartTime).Milliseconds()
			if startTimestamp > 0 {
				// 如果请求的开始时间晚于文件开始时间，需要定位到指定时间点
				var startSample *box.Sample
				if startSample, err = demuxer.SeekTime(uint64(startTimestamp)); err != nil {
					continue
				}
				tsOffset = -int64(startSample.Timestamp)
			}
		}

		var part *ContentPart

		// 遍历处理每个样本
		for track, sample := range demuxer.RangeSample {
			// 检查是否超出结束时间（仅最后一个文件）
			if i == streamCount-1 && int64(sample.Timestamp) > endTime.Sub(stream.StartTime).Milliseconds() {
				break
			}

			// 创建内容片段
			if part == nil {
				part = &ContentPart{
					file:  file,
					Start: sample.Offset,
				}
			}

			// 计算调整后的时间戳
			lastTs = int64(sample.Timestamp + uint32(tsOffset))
			fixSample := *sample
			fixSample.Timestamp += uint32(tsOffset)

			if flag == 0 {
				// 常规 MP4 模式
				fixSample.Offset = sampleOffset + (fixSample.Offset - part.Start)
				part.Size += sample.Size

				// 将样本添加到对应的轨道
				if track.Cid.IsAudio() {
					audioTrack.AddSampleEntry(fixSample)
				} else if track.Cid.IsVideo() {
					videoTrack.AddSampleEntry(fixSample)
				}
			} else {
				// 分片 MP4 模式
				// 读取样本数据
				part.Seek(sample.Offset, io.SeekStart)
				fixSample.Buffers = net.Buffers{make([]byte, sample.Size)}
				part.Read(fixSample.Buffers[0])

				// 创建分片
				var moof, mdat box.IBox
				if track.Cid.IsAudio() {
					moof, mdat = muxer.CreateFlagment(audioTrack, fixSample)
				} else if track.Cid.IsVideo() {
					moof, mdat = muxer.CreateFlagment(videoTrack, fixSample)
				}

				// 添加分片到内容片段
				if moof != nil {
					part.boxies = append(part.boxies, moof, mdat)
					part.Size += int(moof.Size() + mdat.Size())
				}
			}
		}

		// 更新偏移量并添加到片段列表
		if part != nil {
			sampleOffset += int64(part.Size)
			parts = append(parts, part)
		}
	}

	if flag == 0 {
		// 常规 MP4 模式：生成完整的 MP4 文件
		moovSize := muxer.MakeMoov().Size()
		dataSize := uint64(sampleOffset - mdatOffset)

		// 设置内容长度
		w.Header().Set("Content-Length", fmt.Sprintf("%d", uint64(sampleOffset)+moovSize))

		// 调整样本偏移量以适应 MOOV box
		for _, track := range muxer.Tracks {
			for i := range track.Samplelist {
				track.Samplelist[i].Offset += int64(moovSize)
			}
		}

		// 创建 MDAT box
		mdatBox := box.CreateBaseBox(box.TypeMDAT, dataSize+box.BasicBoxLen)

		var freeBox *box.FreeBox
		if mdatBox.HeaderSize() == box.BasicBoxLen {
			freeBox = box.CreateFreeBox(nil)
		}

		var written, totalWritten int64

		// 写入文件头部（FTYP、MOOV、FREE、MDAT header）
		totalWritten, err = box.WriteTo(w, ftyp, muxer.MakeMoov(), freeBox, mdatBox)
		if err != nil {
			return
		}

		// 写入所有内容片段的数据
		for _, part := range parts {
			part.Seek(part.Start, io.SeekStart)
			written, err = io.CopyN(w, part, int64(part.Size))
			if err != nil {
				return
			}
			totalWritten += written
		}
	} else {

		// 检查轨道数量是否发生变化
		//if trackCount != len(muxer.Tracks) {
		if flag == mp4.FLAG_FRAGMENT {
			// 分片模式下重新生成 MOOV box
			moov = muxer.MakeMoov()
		}
		//}

		// 分片 MP4 模式：输出分片格式
		var children []box.IBox
		var totalSize uint64

		// 添加文件头和所有分片
		children = append(children, ftyp, moov)
		totalSize += uint64(ftyp.Size() + moov.Size())

		for _, part := range parts {
			totalSize += uint64(part.Size)
			children = append(children, part.boxies...)
		}

		// 设置内容长度并写入数据
		w.Header().Set("Content-Length", fmt.Sprintf("%d", totalSize))
		_, err = box.WriteTo(w, children...)
		if err != nil {
			return
		}
	}
}

// publisherPollInterval 是等待流上线时的轮询间隔。
const publisherPollInterval = 100 * time.Millisecond

// waitForPublisher 在 timeout 内按 interval 轮询等待流上线。
// 拉流刚发起或设备刚重连时，publisher 往往比录制请求晚数秒出现；旧实现
// 立即返回 not found，调用方拿到错误后不会重试，整段录像即丢失。
// 返回 false 表示超时、ctx 取消或 timeout<=0。
func waitForPublisher(ctx context.Context, streamPath string, timeout, interval time.Duration,
	get func(string) (*m7s.Publisher, bool)) bool {
	if timeout <= 0 {
		return false
	}
	if _, ok := get(streamPath); ok {
		return true
	}
	if interval <= 0 {
		interval = publisherPollInterval
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return false
		case <-ticker.C:
			if _, ok := get(streamPath); ok {
				return true
			}
		}
	}
}

// classifyRecordAPIError 把录制 API 的哨兵错误映射为 gRPC 状态码：
// not found → 404、同 key 并发注册 → 409。已在录制的重复 start 在 StartRecord
// 里按幂等成功返回（200 + 已有 task），409 只剩 Records.AddTask 的并发拒绝
// 路径；ErrRecordExists 映射保留以兼容其它调用路径。grpc-gateway 对未包装的
// 普通 error 一律返回 500，调用方无法区分"流还没起来（可重试）"与真实故障。
// 已是状态错误的（限流 503、存储不可用等）原样返回。
func classifyRecordAPIError(err error) error {
	// gotask 的 ExistTaskError 是【值类型】（func (e ExistTaskError) Error() string），
	// errors.As 用根类型 *task.ExistTaskError 匹配不到值，于是重复 start 会漏成 500。
	// 两种形态都要匹配：AddTask 拒绝产出的是值，调用方包装时可能取到指针。
	var existVal task.ExistTaskError
	var existPtr *task.ExistTaskError
	switch {
	case errors.Is(err, pkg.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, pkg.ErrRecordExists):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.As(err, &existVal), errors.As(err, &existPtr):
		// Records 的同一个录制 key（FilePath）已有任务：重复/并发 start 的收尾路径。
		// 用固定文本而不是 err.Error()：ExistTaskError.Error() 取的是任务 key，
		// 对畸形（Task 为空）实例会 panic，且真实消息是没信息量的 ". exist"。
		return status.Error(codes.AlreadyExists, "record exists")
	}
	return err
}

// waitPublisherBeforeRecord 在配置的等待窗口（mp4.record.waitforpublisher）内等待流上线。
// 只在流确实不在时才等待，正常路径无额外开销。
func (p *MP4Plugin) waitPublisherBeforeRecord(ctx context.Context, streamPath string) {
	timeout := p.RecordConfig.WaitForPublisher
	if timeout <= 0 {
		return
	}
	if _, ok := p.Server.Streams.SafeGet(streamPath); ok {
		return
	}
	p.Info("recording waits for stream to be published", "streamPath", streamPath, "timeout", timeout)
	if waitForPublisher(ctx, streamPath, timeout, publisherPollInterval, p.Server.Streams.SafeGet) {
		p.Info("stream published, continuing recording start", "streamPath", streamPath)
		return
	}
	p.Warn("stream is still not published after waiting", "streamPath", streamPath, "timeout", timeout)
}

// validateRecordingStorage 走可注入的校验入口（见 MP4Plugin.storageValidator）。
func (p *MP4Plugin) validateRecordingStorage() error {
	if p.storageValidator != nil {
		return p.storageValidator()
	}
	return p.Server.ValidateRecordingStorage()
}

func (p *MP4Plugin) StartRecord(ctx context.Context, req *mp4pb.ReqStartRecord) (res *mp4pb.ResponseStartRecord, err error) {
	defer func() {
		err = classifyRecordAPIError(err)
	}()
	var filePath = "."
	var fileName = ""
	var fragment = time.Minute
	var duration time.Duration // 录制时长
	if req.Fragment != "" {
		fragment, err = parseDurationWithDefault(req.Fragment)
		if err != nil {
			return nil, fmt.Errorf("invalid fragment: %w", err)
		}
	}
	if req.Duration != "" {
		duration, err = parseDurationWithDefault(req.Duration)
		if err != nil {
			return nil, fmt.Errorf("invalid duration: %w", err)
		}
	}
	if req.FilePath != "" {
		filePath = req.FilePath
	}
	if req.FileName != "" {
		fileName = req.FileName
	}
	p.Debug("mp4 plugin start record", "streamPath", req.StreamPath, "filePath", filePath, "fileName", fileName, "fragment", fragment, "duration", duration)
	recordType, err := normalizeMP4RecordType(req.GetType())
	if err != nil {
		return nil, err
	}
	res = &mp4pb.ResponseStartRecord{}
	recordJob, recordExists := p.Server.Records.Find(func(job *m7s.RecordJob) bool {
		if job.StreamPath != req.StreamPath {
			return false
		}
		// 如果两者都指定了文件名，需要完全匹配
		if req.FileName != "" && job.RecConf.FileName != "" {
			return job.RecConf.FilePath == filePath && job.RecConf.FileName == req.FileName
		}
		// 如果只有路径匹配，也认为是同一个录制任务。
		// 必须用补全默认值后的 filePath：调用方通常不传 filePath（默认 "."），
		// 直接用 req.FilePath 会永远匹配不到，重复 start 仍会落到 AddTask 的 409。
		return job.RecConf.FilePath == filePath
	})
	if recordExists {
		// 同一目标已在录制（可能是自动续录刚拉起的新段）：按幂等成功返回已有任务。
		// 自动续录默认开启后，业务补偿 /mp4/api/start 很可能撞上刚续录的任务；
		// 返回 409 会让调用方误判失败并重试/告警。返回已有 task 指针，调用方
		// 按「确保录制在跑」处理即可。
		if recordJob != nil {
			res.Data = uint64(recordJob.GetTaskPointer())
		}
		p.Info("record already running, returning existing task",
			"streamPath", req.StreamPath, "filePath", filePath)
		return
	}

	// 系统拉流/设备重连导致 publisher 滞后时不要立刻失败：等待窗口内流上线即继续录制。
	// 放在参数校验/重复检查之后、申请录制名额之前：既不让非法或重复请求白等，
	// 也不在等待期间占用并发名额。
	p.waitPublisherBeforeRecord(ctx, req.StreamPath)

	// 并发软保护：名额在此取得，成功后在录制任务 dispose 时释放；
	// 之后任何错误路径都由 defer 归还，保证不泄漏名额。
	release, acquireErr := p.acquireRecordingSlot(ctx)
	if acquireErr != nil {
		return nil, recordLimitRefusalError(acquireErr)
	}
	slotHeld := release != nil
	defer func() {
		if slotHeld && release != nil {
			release()
		}
	}()

	// Confirmed via 寸止: REQ-MP4-002 — api/start 支持 type=mp4|fmp4
	recordConf := config.Record{
		Append:   false,
		Fragment: fragment,
		Duration: duration,
		FilePath: filePath,
		FileName: fileName,
		Type:     recordType,
	}

	var stream *m7s.Publisher
	var ok bool
	if stream, ok = p.Server.Streams.SafeGet(req.StreamPath); !ok {
		err = pkg.ErrNotFound
		return
	}
	if err = p.validateRecordingStorage(); err != nil {
		return nil, err
	}
	// 名额所有权移交给录制任务：任务 dispose（含启动失败）时释放一次。
	// cutoff 必须在录制任务启动前捕获：它用于「覆盖同流旧意图」时旧条目的待合并
	// 窗口上界，必须早于本场首段的 created_at，否则旧条目会把本场的段拼进旧文件。
	cutoff := time.Now()
	job := p.RecordWithDispose(stream, recordConf, nil, release)
	p.Debug("mp4 record job", "taskPtr", uint64(job.GetTaskPointer()))
	res.Data = uint64(job.GetTaskPointer())
	if err = job.WaitStarted(); err != nil {
		return
	}
	slotHeld = false
	// 登记「断流自动续录」意图：仅 mp4.record.autoresume.enable 且指定了
	// duration 的连续录制生效；duration=0 的无限录制不登记（避免无限续录）。
	p.registerResumeIntentWithCutoff(req.StreamPath, recordConf, cutoff)
	return
}

func (p *MP4Plugin) StopRecord(ctx context.Context, req *mp4pb.ReqStopRecord) (res *mp4pb.ResponseStopRecord, err error) {
	// 停止一个不存在的录制返回 404（幂等语义），不要再用 500 让调用方误判为服务端故障。
	defer func() {
		err = classifyRecordAPIError(err)
	}()
	res = &mp4pb.ResponseStopRecord{}
	// 用户显式停止：先取消自动续录意图，避免停录后又被看护任务拉起。
	// 放在查找任务之前：即使任务已自然结束（not found 路径）也要清掉意图。
	// 被取消的意图同时登记待合并：最后一段要等 trailer 重写 + 上传 + 延迟写库
	// 后才定稿，这里直接入队只会合到 n-1 段。
	clearedIntent := p.forgetResumeIntent(req.StreamPath)
	p.trackPendingMerge(clearedIntent)
	var recordJob *m7s.RecordJob
	recordJob, _ = p.Server.Records.Find(func(job *m7s.RecordJob) bool {
		return job.StreamPath == req.StreamPath
	})
	if recordJob != nil {
		t := recordJob.GetTask()
		if t != nil {
			res.Data = uint64(uintptr(unsafe.Pointer(t)))
			t.Stop(task.ErrStopByUser)
		}
		return
	}
	if clearedIntent != nil {
		// 录制已结束（断流后 RecordJob 已 dispose），但自动续录意图仍在：本次
		// stop 取消了待续录。按成功返回，否则调用方收到 404 却看到流恢复后又被拉起。
		p.Info("auto resume intent cancelled by stop", "streamPath", req.StreamPath)
		return
	}
	err = pkg.ErrNotFound
	return
}

func (p *MP4Plugin) EventStart(ctx context.Context, req *mp4pb.ReqEventRecord) (res *mp4pb.ResponseEventRecord, err error) {
	beforeDuration := p.BeforeDuration
	afterDuration := p.AfterDuration
	res = &mp4pb.ResponseEventRecord{}
	if req.BeforeDuration != "" {
		beforeDuration, err = time.ParseDuration(req.BeforeDuration)
		if err != nil {
			p.Error("EventStart", "error", err)
		}
	}
	if req.AfterDuration != "" {
		afterDuration, err = time.ParseDuration(req.AfterDuration)
		if err != nil {
			p.Error("EventStart", "error", err)
		}
	}
	recordType, typeErr := normalizeMP4RecordType(req.GetType())
	if typeErr != nil {
		return nil, typeErr
	}
	//recorder := p.Meta.Recorder(config.Record{})
	var tmpJob *m7s.RecordJob
	tmpJob, _ = p.Server.Records.Find(func(job *m7s.RecordJob) bool {
		return job.StreamPath == req.StreamPath
	})
	if tmpJob == nil { //为空表示没有正在进行的录制，也就是没有自动录像，则进行正常的事件录像
		// 事件录像与 StartRecord 共用并发名额：不能绕过
		// mp4.limits.maxconcurrentrecordings 直接开录。名额先于流查找申请（与
		// StartRecord 顺序一致），之后所有未启动/错误路径都由 defer 归还；
		// 录制任务启动成功后所有权移交，由 dispose 回调释放。
		release, acquireErr := p.acquireRecordingSlot(ctx)
		if acquireErr != nil {
			return nil, recordLimitRefusalError(acquireErr)
		}
		slotHeld := release != nil
		defer func() {
			if slotHeld {
				release()
			}
		}()
		if stream, ok := p.Server.Streams.SafeGet(req.StreamPath); ok {
			// Confirmed via 寸止: REQ-MP4-002 — 事件录像支持 type
			recordConf := config.Record{
				Append:   false,
				Fragment: 0,
				FilePath: filepath.Join(p.EventRecordFilePath, stream.StreamPath, time.Now().Local().Format("2006-01-02-15-04-05")),
				Mode:     config.RecordModeEvent,
				Type:     recordType,
				Event: &config.RecordEvent{
					EventId:        req.EventId,
					EventLevel:     req.EventLevel,
					EventName:      req.EventName,
					EventDesc:      req.EventDesc,
					BeforeDuration: uint32(beforeDuration / time.Millisecond),
					AfterDuration:  uint32(afterDuration / time.Millisecond),
				},
			}
			//recordJob := recorder.GetRecordJob()
			var subconfig config.Subscribe
			defaults.SetDefaults(&subconfig)
			subconfig.BufferTime = beforeDuration
			eventJob := p.RecordWithDispose(stream, recordConf, &subconfig, release)
			if startErr := eventJob.WaitStarted(); startErr != nil {
				// 未启动的任务不会触发 dispose 回调，由上面的 defer 归还名额。
				return nil, startErr
			}
			slotHeld = false // 名额所有权移交给录制任务
		}
	} else {
		if tmpJob.Event != nil { //当前有事件录像正在录制，则更新该录像的结束时间
			tmpJob.Event.AfterDuration = tmpJob.Subscriber.VideoReader.AbsTime + uint32(afterDuration/time.Millisecond)
			if p.DB != nil {
				p.DB.Save(&tmpJob.Event)
			}
		} else { //当前有自动录像正在录制，则生成事件录像的记录，而不去生成事件录像的文件
			newEvent := &config.RecordEvent{
				EventId:        req.EventId,
				EventLevel:     req.EventLevel,
				EventName:      req.EventName,
				EventDesc:      req.EventDesc,
				BeforeDuration: uint32(beforeDuration / time.Millisecond),
				AfterDuration:  uint32(afterDuration / time.Millisecond),
			}
			if p.DB != nil {
				// Calculate total duration as the sum of BeforeDuration and AfterDuration
				totalDuration := newEvent.BeforeDuration + newEvent.AfterDuration

				// Calculate StartTime and EndTime based on current time and durations
				now := time.Now()
				startTime := now.Add(-time.Duration(newEvent.BeforeDuration) * time.Millisecond)
				endTime := now.Add(time.Duration(newEvent.AfterDuration) * time.Millisecond)

				p.DB.Save(&m7s.EventRecordStream{
					RecordEvent: newEvent,
					RecordStream: m7s.RecordStream{
						StreamPath: req.StreamPath,
						Duration:   totalDuration,
						StartTime:  startTime,
						EndTime:    endTime,
						Type:       recordType,
					},
				})
			}
		}
	}
	return res, err
}

func (p *MP4Plugin) List(ctx context.Context, req *mp4pb.ReqRecordList) (resp *pb.RecordResponseList, err error) {
	globalReq := &pb.ReqRecordList{
		StreamPath: req.StreamPath,
		Range:      req.Range,
		Start:      req.Start,
		End:        req.End,
		PageNum:    req.PageNum,
		PageSize:   req.PageSize,
		Type:       "mp4",
		EventLevel: req.EventLevel,
	}
	return p.Server.GetRecordList(ctx, globalReq)
}

func (p *MP4Plugin) Catalog(ctx context.Context, req *emptypb.Empty) (resp *pb.ResponseCatalog, err error) {
	return p.Server.GetRecordCatalog(ctx, &pb.ReqRecordCatalog{Type: "mp4"})
}

func (p *MP4Plugin) Delete(ctx context.Context, req *mp4pb.ReqRecordDelete) (resp *pb.ResponseDelete, err error) {
	globalReq := &pb.ReqRecordDelete{
		StreamPath: req.StreamPath,
		Ids:        req.Ids,
		StartTime:  req.StartTime,
		EndTime:    req.EndTime,
		Range:      req.Range,
		Type:       "mp4",
	}
	return p.Server.DeleteRecord(ctx, globalReq)
}
