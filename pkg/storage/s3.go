//go:build s3

package storage

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
	"m7s.live/v5/pkg/config"
)

// isS3NotFoundError 使用 AWS SDK 类型断言判断是否为 404 错误，避免脆弱的字符串匹配
func isS3NotFoundError(err error) bool {
	if aerr, ok := err.(awserr.Error); ok {
		switch aerr.Code() {
		case s3.ErrCodeNoSuchKey, "NotFound", "NoSuchBucket":
			return true
		}
	}
	return false
}

// S3StorageConfig S3存储配置
type S3StorageConfig struct {
	Endpoint        string        `desc:"S3服务端点"`
	Region          string        `desc:"AWS区域" default:"us-east-1"`
	AccessKeyID     string        `desc:"S3访问密钥ID"`
	SecretAccessKey string        `desc:"S3秘密访问密钥"`
	Bucket          string        `desc:"S3存储桶名称"`
	PathPrefix      string        `desc:"文件路径前缀"`
	ForcePathStyle  bool          `desc:"强制路径样式（MinIO需要）"`
	UseSSL          bool          `desc:"是否使用SSL" default:"true"`
	Timeout         time.Duration `desc:"单次上传超时时间" default:"15m"`
	MaxRetries      int           `desc:"上传失败最大重试次数" default:"3"`
	RetryInterval   time.Duration `desc:"重试基础间隔（指数退避）" default:"5s"`
	PartSize        int64         `desc:"multipart 分片大小（字节），默认 64MB" default:"67108864"`
	Concurrency     int           `desc:"number of concurrent multipart part uploads; lower values reduce concurrent disk read pressure" default:"2"`
	ConnectTimeout  time.Duration `desc:"TCP 连接超时" default:"10s"`
	TempDir         string        `desc:"本地临时文件目录，为空时使用系统临时目录"`
	// RequireTempDir 开启后，未配置 TempDir 时拒绝创建 S3 后端。
	// 动机：TempDir 为空会回落到系统 /tmp，而该目录默认不在崩溃恢复扫描集合内
	// （安全取舍），录像残留将无法自动恢复。生产环境应开启此项，让漏配在部署时
	// 直接失败而不是静默丢数据。
	RequireTempDir bool `yaml:"requiretempdir" default:"false" desc:"是否强制要求配置 tempdir（未配置时拒绝启动）"`
}

// effectiveTempDir 返回 S3 临时文件应写入的目录。
// 未配置或仅含空白字符时回退到系统临时目录，保持原有行为。
// 第二个返回值表示 tempdir 是否被显式配置：调用方据此决定是否需要创建目录，
// 「是否配置」这一个判断只有这里一处。
func effectiveTempDir(cfg *S3StorageConfig) (dir string, configured bool) {
	if cfg != nil {
		if d := strings.TrimSpace(cfg.TempDir); d != "" {
			return d, true
		}
	}
	return os.TempDir(), false
}

func (c *S3StorageConfig) GetType() StorageType {
	return StorageTypeS3
}

func (c *S3StorageConfig) Validate() error {
	_, err := c.validateAndNormalizeEndpoint()
	return err
}

func (c *S3StorageConfig) validateAndNormalizeEndpoint() (string, error) {
	if c.AccessKeyID == "" {
		return "", fmt.Errorf("%w: access_key_id is required for S3 storage", ErrInvalidStorageConfig)
	}
	if c.SecretAccessKey == "" {
		return "", fmt.Errorf("%w: secret_access_key is required for S3 storage", ErrInvalidStorageConfig)
	}
	if c.Bucket == "" {
		return "", fmt.Errorf("%w: bucket is required for S3 storage", ErrInvalidStorageConfig)
	}
	if c.RequireTempDir && strings.TrimSpace(c.TempDir) == "" {
		return "", fmt.Errorf("%w: storage.s3.tempdir is required", ErrInvalidStorageConfig)
	}
	return normalizeS3Endpoint(c.Endpoint, c.UseSSL)
}

func normalizeS3Endpoint(endpoint string, useSSL bool) (string, error) {
	if endpoint == "" {
		return "", nil
	}

	normalized := endpoint
	if !strings.Contains(normalized, "://") {
		scheme := "http"
		if useSSL {
			scheme = "https"
		}
		normalized = scheme + "://" + normalized
	}

	parsed, err := url.Parse(normalized)
	if err != nil || parsed.Hostname() == "" {
		return "", fmt.Errorf("%w: S3 endpoint must use HTTP or HTTPS and include a host", ErrInvalidStorageConfig)
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("%w: S3 endpoint must use HTTP or HTTPS and include a host", ErrInvalidStorageConfig)
	}
	return parsed.String(), nil
}

// getTimeout 获取上传超时时间，默认 15 分钟
func (c *S3StorageConfig) getTimeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return 15 * time.Minute
}

// retryConfig 获取重试配置
func (c *S3StorageConfig) retryConfig() RetryConfig {
	return RetryConfig{
		MaxRetries:    c.MaxRetries,
		RetryInterval: c.RetryInterval,
	}
}

// getConnectTimeout 获取 TCP 连接超时，默认 10 秒
func (c *S3StorageConfig) getConnectTimeout() time.Duration {
	if c.ConnectTimeout > 0 {
		return c.ConnectTimeout
	}
	return 10 * time.Second
}

// newHTTPClient 创建带优化配置的 HTTP Client
func (c *S3StorageConfig) newHTTPClient() *http.Client {
	connectTimeout := c.getConnectTimeout()
	return &http.Client{
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   connectTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   connectTimeout,
			ResponseHeaderTimeout: 60 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   10,
			ExpectContinueTimeout: 5 * time.Second,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		},
	}
}

// S3Storage S3存储实现
type S3Storage struct {
	config     *S3StorageConfig
	s3Client   *s3.S3
	uploader   *s3manager.Uploader
	downloader *s3manager.Downloader
}

// NewS3Storage 创建S3存储实例
func NewS3Storage(cfg *S3StorageConfig) (*S3Storage, error) {
	normalizedEndpoint, err := cfg.validateAndNormalizeEndpoint()
	if err != nil {
		return nil, err
	}

	// 创建AWS配置
	awsConfig := &aws.Config{
		Region:           aws.String(cfg.Region),
		Credentials:      credentials.NewStaticCredentials(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		S3ForcePathStyle: aws.Bool(cfg.ForcePathStyle),
		HTTPClient:       cfg.newHTTPClient(),
	}

	// 设置端点（用于MinIO或其他S3兼容服务）
	if normalizedEndpoint != "" {
		awsConfig.Endpoint = aws.String(normalizedEndpoint)
		awsConfig.DisableSSL = aws.Bool(strings.HasPrefix(normalizedEndpoint, "http://"))
	}

	// 创建AWS会话
	sess, err := session.NewSession(awsConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create AWS session: %w", err)
	}

	// 创建S3客户端
	s3Client := s3.New(sess)

	// 测试连接
	if err := testS3Connection(s3Client, cfg.Bucket); err != nil {
		return nil, fmt.Errorf("S3 connection test failed: %w", err)
	}

	// Create the uploader with the configured part size and concurrency.
	uploader := newS3Uploader(sess, cfg)

	return &S3Storage{
		config:     cfg,
		s3Client:   s3Client,
		uploader:   uploader,
		downloader: s3manager.NewDownloader(sess),
	}, nil
}

// newS3Uploader builds the S3 uploader. PartSize and Concurrency only override
// the SDK defaults when positive. A negative Concurrency is clamped to 1: the
// SDK panics on a negative concurrency (zero is reset to the SDK default).
// Note: the runtime default of 2 comes from the `default:"2"` struct tag, applied
// by the config system; a zero here means "keep the SDK default (5)".
func newS3Uploader(sess *session.Session, cfg *S3StorageConfig) *s3manager.Uploader {
	return s3manager.NewUploader(sess, func(u *s3manager.Uploader) {
		if cfg.PartSize > 0 {
			u.PartSize = cfg.PartSize
		}
		if cfg.Concurrency > 0 {
			u.Concurrency = cfg.Concurrency
		} else if cfg.Concurrency < 0 {
			u.Concurrency = 1
		}
	})
}

func (s *S3Storage) GetKey() string {
	return "s3"
}
func (s *S3Storage) CreateFile(ctx context.Context, path string) (File, error) {
	objectKey := s.getObjectKey(path)
	return &S3File{
		storage:   s,
		objectKey: objectKey,
		ctx:       ctx,
		readOnly:  false,
	}, nil
}

func (s *S3Storage) OpenFile(ctx context.Context, path string) (File, error) {
	objectKey := s.getObjectKey(path)
	return &S3File{
		storage:   s,
		objectKey: objectKey,
		ctx:       ctx,
		readOnly:  true, // 只读模式
	}, nil
}

func (s *S3Storage) Delete(ctx context.Context, path string) error {
	objectKey := s.getObjectKey(path)

	_, err := s.s3Client.DeleteObjectWithContext(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.config.Bucket),
		Key:    aws.String(objectKey),
	})

	return err
}

func (s *S3Storage) Exists(ctx context.Context, path string) (bool, error) {
	objectKey := s.getObjectKey(path)

	_, err := s.s3Client.HeadObjectWithContext(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.config.Bucket),
		Key:    aws.String(objectKey),
	})

	if err != nil {
		if isS3NotFoundError(err) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

func (s *S3Storage) GetSize(ctx context.Context, path string) (int64, error) {
	objectKey := s.getObjectKey(path)

	result, err := s.s3Client.HeadObjectWithContext(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.config.Bucket),
		Key:    aws.String(objectKey),
	})

	if err != nil {
		if isS3NotFoundError(err) {
			return 0, ErrFileNotFound
		}
		return 0, err
	}

	if result.ContentLength == nil {
		return 0, nil
	}

	return *result.ContentLength, nil
}

func (s *S3Storage) GetURL(ctx context.Context, path string) (string, error) {
	objectKey := s.getObjectKey(path)

	req, _ := s.s3Client.GetObjectRequest(&s3.GetObjectInput{
		Bucket: aws.String(s.config.Bucket),
		Key:    aws.String(objectKey),
	})

	url, err := req.Presign(24 * time.Hour) // 24小时有效期
	if err != nil {
		return "", err
	}

	return url, nil
}

func (s *S3Storage) List(ctx context.Context, prefix string) ([]FileInfo, error) {
	objectPrefix := s.getObjectKey(prefix)

	var files []FileInfo

	err := s.s3Client.ListObjectsV2PagesWithContext(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.config.Bucket),
		Prefix: aws.String(objectPrefix),
	}, func(page *s3.ListObjectsV2Output, lastPage bool) bool {
		for _, obj := range page.Contents {
			// 移除路径前缀
			fileName := *obj.Key
			if s.config.PathPrefix != "" {
				fileName = strings.TrimPrefix(fileName, strings.TrimSuffix(s.config.PathPrefix, "/")+"/")
			}

			files = append(files, FileInfo{
				Name:         fileName,
				Size:         *obj.Size,
				LastModified: *obj.LastModified,
				ETag:         *obj.ETag,
			})
		}
		return true
	})

	return files, err
}

func (s *S3Storage) Close() error {
	// S3客户端无需显式关闭
	return nil
}

// DownloadTo 把 S3 对象下载到调用方指定的本地路径。
// 实现 storage.Downloader，供录制多段合并等需要本地文件句柄的场景使用。
// 与 downloadToTemp 同构，只是目标文件由调用方给出：失败时删除半成品，
// 对象不存在映射为 ErrFileNotFound。
func (s *S3Storage) DownloadTo(ctx context.Context, path, localPath string) error {
	objectKey := s.getObjectKey(path)

	f, err := os.Create(localPath)
	if err != nil {
		return fmt.Errorf("failed to create local file %q: %w", localPath, err)
	}

	if _, err := s.downloader.DownloadWithContext(ctx, f, &s3.GetObjectInput{
		Bucket: aws.String(s.config.Bucket),
		Key:    aws.String(objectKey),
	}); err != nil {
		f.Close()
		os.Remove(localPath)
		if isS3NotFoundError(err) {
			return ErrFileNotFound
		}
		return fmt.Errorf("failed to download from S3: %w", err)
	}

	if err := f.Close(); err != nil {
		os.Remove(localPath)
		return fmt.Errorf("failed to close local file %q: %w", localPath, err)
	}
	return nil
}

var _ Downloader = (*S3Storage)(nil)

// getObjectKey 获取S3对象键
func (s *S3Storage) getObjectKey(path string) string {
	if s.config.PathPrefix != "" {
		return strings.TrimSuffix(s.config.PathPrefix, "/") + "/" + path
	}
	return path
}

// testS3Connection 测试S3连接
func testS3Connection(s3Client *s3.S3, bucket string) error {
	_, err := s3Client.HeadBucket(&s3.HeadBucketInput{
		Bucket: aws.String(bucket),
	})
	return err
}

// S3File S3文件读写器
type S3File struct {
	mu        sync.Mutex
	storage   *S3Storage
	objectKey string
	ctx       context.Context
	tempFile  *os.File // 本地临时文件，用于支持随机访问
	// bw 顺序写缓冲(1MB):录制热路径每帧一次小写,多路直写会把机械盘
	// IOPS 打满导致全局 write 停顿(订阅者被 ring discard → 录制重启雪崩)。
	// 任何绕过 bw 直接访问 tempFile 的路径必须先 flushBuf()。
	bw       *bufio.Writer
	filePath string            // 临时文件路径
	readOnly bool              // 只读模式，不上传到S3
	metadata map[string]string // 用户自定义元数据，上传时携带
}

// flushBuf 把写缓冲落到 tempFile。所有随机访问(Seek/ReadAt/WriteAt/Sync/
// Stat/上传/LocalFd)前必须调用,否则读到/传到不完整数据。调用方需持有 w.mu。
func (w *S3File) flushBuf() error {
	if w.bw != nil && w.bw.Buffered() > 0 {
		return w.bw.Flush()
	}
	return nil
}

// SetMetadata 设置上传到 S3 时携带的用户元数据，须在 Close 前调用。
func (w *S3File) SetMetadata(key, value string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.metadata == nil {
		w.metadata = make(map[string]string)
	}
	w.metadata[key] = value
}

func (w *S3File) Name() string {
	return w.objectKey
}

func (w *S3File) Write(p []byte) (n int, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tempFile == nil {
		if err = w.createTempFile(); err != nil {
			return 0, err
		}
	}
	if w.bw == nil {
		w.bw = bufio.NewWriterSize(w.tempFile, 1<<20)
	}
	return w.bw.Write(p)
}

func (w *S3File) Read(p []byte) (n int, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tempFile == nil {
		if err = w.downloadToTemp(); err != nil {
			return 0, err
		}
	}
	if err = w.flushBuf(); err != nil {
		return 0, err
	}
	return w.tempFile.Read(p)
}

func (w *S3File) WriteAt(p []byte, off int64) (n int, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tempFile == nil {
		if err = w.createTempFile(); err != nil {
			return 0, err
		}
	}
	if err = w.flushBuf(); err != nil {
		return 0, err
	}
	return w.tempFile.WriteAt(p, off)
}

func (w *S3File) ReadAt(p []byte, off int64) (n int, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tempFile == nil {
		if err = w.downloadToTemp(); err != nil {
			return 0, err
		}
	}
	if err = w.flushBuf(); err != nil {
		return 0, err
	}
	return w.tempFile.ReadAt(p, off)
}

func (w *S3File) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.readOnly {
		if w.tempFile != nil {
			return w.tempFile.Sync()
		}
		return nil
	}
	if err := w.flushBuf(); err != nil {
		return err
	}
	if w.tempFile != nil {
		if err := w.tempFile.Sync(); err != nil {
			return err
		}
	}
	return w.uploadTempFile()
}

func (w *S3File) Seek(offset int64, whence int) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tempFile == nil {
		if err := w.downloadToTemp(); err != nil {
			return 0, err
		}
	}
	// 缓冲中的字节属于 seek 前的写入位置,必须先落盘再移动偏移。
	if err := w.flushBuf(); err != nil {
		return 0, err
	}
	return w.tempFile.Seek(offset, whence)
}

func (w *S3File) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.readOnly {
		defer func() { _ = w.cleanup(true) }()
		if w.tempFile != nil {
			return w.tempFile.Sync()
		}
		return nil
	}
	if err := w.flushBuf(); err != nil {
		// flush 失败=数据不完整,与 Sync 失败同语义:保留文件供补传。
		defer func() { _ = w.cleanup(false) }()
		return err
	}
	if w.tempFile != nil {
		if err := w.tempFile.Sync(); err != nil {
			// Sync 失败时保留文件而非删除：经 FinalizeFromTemp 接管后
			// w.filePath 即调用方的临时文件，删除它会导致上层补传逻辑
			// (MoveToPendingDir) 找不到文件而丢数据。与上传失败分支一致。
			defer func() { _ = w.cleanup(false) }()
			return err
		}
	}
	err := w.uploadTempFile()
	// 上传失败时保留临时文件（供补传，由调用方经 m7s.RecoverFailedUpload 登记），成功时删除
	_ = w.cleanup(err == nil)
	return err
}

// cleanup 清理临时文件。deleteFile=true 时删除磁盘文件，否则仅关闭句柄保留文件。
//
// 返回 Close/Remove 的错误，供 Discard 透传：上传路径可以忽略清理失败
// （文件残留在临时目录不影响已上传的对象），但丢弃低于最小时长的片段时，
// 删不掉就等于丢弃策略没生效，调用方必须能看见。
func (w *S3File) cleanup(deleteFile bool) error {
	w.bw = nil
	var errs []error
	if w.tempFile != nil {
		if err := w.tempFile.Close(); err != nil {
			errs = append(errs, err)
		}
		w.tempFile = nil
	}
	if deleteFile && w.filePath != "" {
		if err := os.Remove(w.filePath); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
		w.filePath = ""
	}
	return errors.Join(errs...)
}

// Discard 放弃本次上传：丢弃写入缓冲，关闭本地暂存句柄并删除暂存文件，
// 绝不调用上传。实现 storage.Discarder。可重复调用。
//
// 删除/关闭失败必须返回给调用方——吞掉会让被丢弃片段的临时文件静默残留。
func (w *S3File) Discard() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// 缓冲里的字节属于即将被丢弃的内容，不能落盘（cleanup 也会清 bw）。
	return w.cleanup(true)
}

var _ Discarder = (*S3File)(nil)

// createTempFile 创建临时文件。
// 配置了 tempdir 时为其创建目录；创建失败直接报错，绝不静默回退到系统临时目录。
func (w *S3File) createTempFile() error {
	dir, configured := effectiveTempDir(w.storage.config)
	if configured {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("failed to create temp dir %q: %w", dir, err)
		}
	}
	// 创建临时文件
	tempFile, err := os.CreateTemp(dir, "s3writer_*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp file in %q: %w", dir, err)
	}
	w.tempFile = tempFile
	w.filePath = tempFile.Name()
	return nil
}

func (w *S3File) Stat() (os.FileInfo, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tempFile == nil {
		return nil, fmt.Errorf("s3 file not initialized")
	}
	// 不 flush 的话 Size() 会少掉缓冲中的字节(上层用它校验完整性)。
	if err := w.flushBuf(); err != nil {
		return nil, err
	}
	return w.tempFile.Stat()
}

// FinalizeFromTemp 让 S3File 直接以 srcPath 指向的完整文件作为上传源，
// 省去调用方「temp → S3File 内部 temp」的全量回拷。
// 后续 Close() 会上传该文件；上传成功删除它，失败保留它供补传。
// 实现 storage.TempFileFinalizer。
func (w *S3File) FinalizeFromTemp(srcPath string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// 旧 tempFile 即将被 srcPath 整体取代,缓冲内容一并作废。
	w.bw = nil
	f, err := adoptUploadTempFile(w.tempFile, w.filePath, srcPath)
	if err != nil {
		w.tempFile = nil
		return fmt.Errorf("finalize from temp: %w", err)
	}
	w.tempFile = f
	w.filePath = srcPath
	return nil
}

// uploadTempFile 上传临时文件到S3，带并发控制和指数退避重试
func (w *S3File) uploadTempFile() error {
	// 解耦上传 ctx 与文件 ctx (= Recorder.Context).
	// Recorder dispose 时其 ctx 被 cancel, 但写好的临时文件应当继续上传完成.
	// WithoutCancel 保留 ctx 的 Values (trace / auth), 但 Done() 永不 close.
	// 上传链路的真实超时由每次 attempt 的 WithTimeout 控制.
	uploadCtx := context.WithoutCancel(w.ctx)

	// 获取上传槽位（并发控制;带超时上限,超时按上传失败处理走 pending 补传）
	if err := AcquireUploadSlotWithTimeout(uploadCtx); err != nil {
		return fmt.Errorf("acquire upload slot: %w", err)
	}
	defer ReleaseUploadSlot()

	// 重置文件指针到开头
	if _, err := w.tempFile.Seek(0, 0); err != nil {
		return fmt.Errorf("failed to seek temp file: %w", err)
	}

	var fileSize int64
	if stat, err := w.tempFile.Stat(); err == nil {
		fileSize = stat.Size()
	}
	log.Printf("[S3] uploading: bucket=%s key=%s size=%d active=%d/%d",
		w.storage.config.Bucket, w.objectKey, fileSize, GetActiveUploads(), GetMaxConcurrentUploads())

	rc := w.storage.config.retryConfig()

	return UploadWithRetry(uploadCtx, rc, "S3", w.objectKey,
		// resetFn: 每次重试前重置文件指针
		func() error {
			_, err := w.tempFile.Seek(0, 0)
			return err
		},
		// uploadFn: 执行单次上传
		func() error {
			timeout := w.storage.config.getTimeout()
			ctx, cancel := context.WithTimeout(uploadCtx, timeout)
			defer cancel()

			uploadInput := &s3manager.UploadInput{
				Bucket: aws.String(w.storage.config.Bucket),
				Key:    aws.String(w.objectKey),
				// Throttle disk reads so concurrent uploads cannot starve recording
				// writes. Use the per-attempt ctx, not uploadCtx: uploadCtx is
				// WithoutCancel and would let a limiter wait outlive the attempt timeout.
				Body:        NewUploadThrottledReadSeeker(ctx, w.tempFile),
				ContentType: aws.String("application/octet-stream"),
			}
			if len(w.metadata) > 0 {
				uploadInput.Metadata = aws.StringMap(w.metadata)
			}

			if _, err := w.storage.uploader.UploadWithContext(ctx, uploadInput); err != nil {
				return fmt.Errorf("failed to upload to S3: %w", err)
			}

			// 上传后校验:对象大小必须与本地文件一致,否则本次视为失败重试。
			// 防止后端返回成功但对象不完整时,上层凭 err==nil 删掉唯一的本地副本。
			if fileSize > 0 {
				head, herr := w.storage.s3Client.HeadObjectWithContext(ctx, &s3.HeadObjectInput{
					Bucket: aws.String(w.storage.config.Bucket),
					Key:    aws.String(w.objectKey),
				})
				if herr != nil {
					return fmt.Errorf("post-upload verify head: %w", herr)
				}
				if remote := aws.Int64Value(head.ContentLength); remote != fileSize {
					return fmt.Errorf("post-upload size mismatch: remote=%d local=%d", remote, fileSize)
				}
			}

			log.Printf("[S3] upload successful: %s", w.objectKey)
			return nil
		},
	)
}

// downloadToTemp 下载S3对象到本地临时文件
func (w *S3File) downloadToTemp() error {
	tempFile, err := os.CreateTemp("", "s3reader_*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}

	w.tempFile = tempFile
	w.filePath = tempFile.Name()

	_, err = w.storage.downloader.DownloadWithContext(w.ctx, tempFile, &s3.GetObjectInput{
		Bucket: aws.String(w.storage.config.Bucket),
		Key:    aws.String(w.objectKey),
	})

	if err != nil {
		tempFile.Close()
		os.Remove(w.filePath)
		if isS3NotFoundError(err) {
			return ErrFileNotFound
		}
		return fmt.Errorf("failed to download from S3: %w", err)
	}

	// 重置文件指针到开始位置
	if _, err = tempFile.Seek(0, 0); err != nil {
		tempFile.Close()
		os.Remove(w.filePath)
		return fmt.Errorf("failed to seek temp file: %w", err)
	}

	return nil
}

var _ TempFileFinalizer = (*S3File)(nil)

// LocalFd 返回 S3File 上传前承载录像数据的本地暂存文件句柄。
// flush 失败时返回 nil(调用方按"不支持本地 fd"走回退路径),
// 避免把带未落盘缓冲的 fd 交给 insert-range 就地改写导致损坏。
// 实现 storage.RangeInserter，供 MP4 trailer 用 fallocate 原地插 moov。
func (w *S3File) LocalFd() *os.File {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.flushBuf(); err != nil {
		return nil
	}
	return w.tempFile
}

var _ RangeInserter = (*S3File)(nil)

func init() {
	Factory["s3"] = func(conf any) (Storage, error) {
		var s3Config S3StorageConfig
		config.Parse(&s3Config, conf.(map[string]any))
		return NewS3Storage(&s3Config)
	}

	// 注册 S3 存储类型 Schema
	RegisterSchema(StorageSchema{
		Type:        "s3",
		Name:        "S3 存储",
		Description: "AWS S3 或兼容 S3 协议的对象存储（如 MinIO）",
		Properties:  GenerateSchemaFromStruct(S3StorageConfig{}),
	})
}
