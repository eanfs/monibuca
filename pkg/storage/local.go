package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
	"gorm.io/gorm"
)

// RecordFile 录像文件记录（避免循环引用，只包含必要字段）
type RecordFile struct {
	ID           uint           `gorm:"primarykey"`
	StartTime    time.Time      `gorm:"column:start_time"`
	EndTime      time.Time      `gorm:"column:end_time"`
	FilePath     string         `gorm:"column:file_path"`
	StreamPath   string         `gorm:"column:stream_path"`
	StorageLevel int            `gorm:"column:storage_level"` // 1=主存储，2=备用存储
	StorageType  string         `gorm:"column:storage_type"`  // 存储类型：local/s3/oss/cos
	RecordLevel  string         `gorm:"column:record_level"`  // 'high'=重要录像，其他=普通录像
	CreatedAt    time.Time      `gorm:"column:created_at"`
	DeletedAt    gorm.DeletedAt `gorm:"index"` // 软删除支持
}

// TableName 指定表名
func (RecordFile) TableName() string {
	return "record_streams"
}

// LocalStorageConfig 本地存储配置（主备两级）
type LocalStorageConfig struct {
	Path                   string `json:"path" yaml:"path"`                                     // 主存储路径
	BackupPath             string `json:"backuppath" yaml:"backuppath"`                         // 备用存储路径（可选）
	OverwritePercent       int    `json:"overwritepercent" yaml:"overwritepercent"`             // 主存储磁盘使用率阈值（0-100，0表示不检查）
	BackupOverwritePercent int    `json:"backupoverwritepercent" yaml:"backupoverwritepercent"` // 备用存储磁盘使用率阈值（0-100）
	FilePathPattern        string `json:"-" yaml:"-"`                                           // 文件路径模式（从 record.filepath 传入，用于数据库查询）
}

func (c *LocalStorageConfig) GetType() StorageType {
	return StorageTypeLocal
}

func (c *LocalStorageConfig) Validate() error {
	if c.OverwritePercent < 0 || c.OverwritePercent > 100 {
		return fmt.Errorf("overwritepercent must be between 0 and 100")
	}
	if c.BackupOverwritePercent < 0 || c.BackupOverwritePercent > 100 {
		return fmt.Errorf("backupoverwritepercent must be between 0 and 100")
	}
	// 如果配置了备用路径，必须配置备用阈值
	return nil
}

// parseLocalStorageConfig 解析配置，支持字符串和对象格式
func parseLocalStorageConfig(config any) (*LocalStorageConfig, error) {
	switch v := config.(type) {
	case string:
		// 兼容旧配置：字符串路径
		return &LocalStorageConfig{
			Path:                   v,
			BackupPath:             "",
			OverwritePercent:       0, // 0 表示不检查磁盘使用率
			BackupOverwritePercent: 0,
		}, nil

	case map[string]any:
		// 新配置：对象格式
		cfg := &LocalStorageConfig{}

		// 解析 path（可选）：未配置或空串都按 "." 处理（见 NewLocalStorage），
		// 与 registry 隐式注入 "." 的历史默认一致；类型错误仍然拒绝。
		if path, ok := v["path"].(string); ok {
			cfg.Path = path
		} else if _, exists := v["path"]; exists && v["path"] != nil {
			return nil, fmt.Errorf("path must be a string")
		}

		// 解析 backuppath（可选）
		if backupPath, ok := v["backuppath"].(string); ok {
			cfg.BackupPath = backupPath
		}

		// 解析 overwritepercent（可选）
		if percent, ok := v["overwritepercent"].(int); ok {
			cfg.OverwritePercent = percent
		} else if percent, ok := v["overwritepercent"].(float64); ok {
			cfg.OverwritePercent = int(percent)
		}

		// 解析 backupoverwritepercent（可选）
		if percent, ok := v["backupoverwritepercent"].(int); ok {
			cfg.BackupOverwritePercent = percent
		} else if percent, ok := v["backupoverwritepercent"].(float64); ok {
			cfg.BackupOverwritePercent = int(percent)
		}

		return cfg, nil

	default:
		return nil, fmt.Errorf("invalid config type for local storage: %T, expected string or map", config)
	}
}

// LocalStorage 本地存储实现
type LocalStorage struct {
	config          *LocalStorageConfig // 存储配置
	db              *gorm.DB            // 数据库连接（用于查询和更新记录）
	globalThreshold float64             // 全局磁盘使用率阈值（来自 mp4.autooverwritediskpercent）
	logger          *slog.Logger        // 日志（由调用方注入，走 slog/LogHandler 才能写入 logs/）
}

// NewLocalStorage 创建本地存储实例
func NewLocalStorage(configAny any) (*LocalStorage, error) {
	config, err := parseLocalStorageConfig(configAny)
	if err != nil {
		return nil, err
	}

	if err := config.Validate(); err != nil {
		return nil, err
	}

	// 空 path 会让存储根退化成进程 cwd（filepath.Abs("") == cwd）。历史部署
	// 依赖这一默认值（registry 未配置 storage.local 时也隐式注入 "."），因此按
	// "." 处理而不是启动失败；根自身/空目标仍由 objectRelPath/isStorageRootTarget
	// 与 os.Root 拒绝，删除范围不会被放大到任意路径。
	if strings.TrimSpace(config.Path) == "" {
		config.Path = "."
	}

	// 验证并创建主存储路径
	absPath, err := filepath.Abs(config.Path)
	if err != nil {
		return nil, fmt.Errorf("invalid path: %w", err)
	}
	if err := os.MkdirAll(absPath, 0755); err != nil {
		return nil, fmt.Errorf("failed to create path: %w", err)
	}

	// 如果配置了备用路径，验证并创建
	if config.BackupPath != "" {
		backupAbsPath, err := filepath.Abs(config.BackupPath)
		if err != nil {
			return nil, fmt.Errorf("invalid backup path: %w", err)
		}
		if err := os.MkdirAll(backupAbsPath, 0755); err != nil {
			return nil, fmt.Errorf("failed to create backup path: %w", err)
		}
	}

	return &LocalStorage{
		config: config,
	}, nil
}

// selectStoragePath 选择存储路径（主存储或备用存储）
// TODO: 后续可在此处实现磁盘使用率检查和自动降级
func (s *LocalStorage) selectStoragePath() (string, error) {
	// 当前简单返回主存储路径
	// 后续可根据磁盘使用率动态选择主存储或备用存储
	return s.config.Path, nil
}

func (s *LocalStorage) GetKey() string {
	return string(s.config.GetType())
}

// GetStoragePath 根据存储级别返回对应的存储路径
// storageLevel: 1=主存储, 2=备用存储
func (s *LocalStorage) GetStoragePath(storageLevel int) string {
	if storageLevel == 2 && s.config.BackupPath != "" {
		return s.config.BackupPath
	}
	return s.config.Path
}

// GetFullPath 根据存储级别和相对路径返回完整路径
// storageLevel: 1=主存储, 2=备用存储
// relativePath: 相对路径（如数据库中的 FilePath）
func (s *LocalStorage) GetFullPath(relativePath string, storageLevel int) string {
	basePath := s.GetStoragePath(storageLevel)
	return filepath.Join(basePath, relativePath)
}

// hasDotDotSegment 报告原始路径按 "/" 或 "\" 分段后是否含有 ".." 段。
// 绝对路径的校验必须看原始输入：先 Clean 再比较会让
// "/store/link/../x"（link 指向根外）这类「校验的路径」与「内核解析的路径」
// 不一致，形成校验器-消费者解析差异。
func hasDotDotSegment(path string) bool {
	for _, comp := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if comp == ".." {
			return true
		}
	}
	return false
}

// isRootEscapeError 报告 os.Root 返回的「路径逃出根」错误。
// Go 未导出 errPathEscapes 哨兵值（os 包的内部变量），errors.Is 无法识别，
// 只能按错误文本匹配；这是一处已知的脆弱点，收敛到单一 helper 以便将来 Go
// 提供导出 API 时只改这里。注意必须先排除 os.IsNotExist / os.IsPermission：
// 它们分别表示「不存在」与「真实的权限/IO 错误」，都不是路径逃逸。
func isRootEscapeError(err error) bool {
	if err == nil || os.IsNotExist(err) || os.IsPermission(err) {
		return false
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err != nil && strings.Contains(pe.Err.Error(), "path escapes from parent")
	}
	return false
}

// LocateWithin 校验并规范化 path，返回其所在存储根的绝对路径 base 与根内相对名 rel。
// 调用方对既有文件的任何读写/替换都必须通过 os.OpenRoot(base) 操作 rel，
// 不得用字符串重新拼接后直接 os.* 打开（校验与使用之间可能被替换符号链接）。
//
// 绝对路径输入只允许落在对应存储根内，且原始输入含 ".." 段时一律拒绝：合法的
// 绝对 DB 路径不需要 ".."，而带 ".." 的组合在符号链接下可能让词法校验与内核
// 解析给出不同结果。相对路径按 objectRelPath 校验（含 Win32 尾部空格/点归一化）。
// 内核侧用 os.Root 复核：路径已存在时 Stat（符号链接越界会失败）；尚不存在时
// 要求父目录在根内且存在。只有真正的越界才返回 ErrInvalidObjectPath——
// 文件/父目录不存在返回 ErrFileNotFound，权限/IO 等错误包装后原样返回。
func (s *LocalStorage) LocateWithin(path string, storageLevel int) (base, rel string, err error) {
	if storageLevel == 0 {
		storageLevel = 1
	}
	base = s.GetStoragePath(storageLevel)
	if isUnsafeStorageRoot(base) {
		return "", "", ErrInvalidObjectPath
	}

	if filepath.IsAbs(path) {
		if hasDotDotSegment(path) {
			return "", "", ErrInvalidObjectPath
		}
		r, err := relativeWithin(base, path)
		if err != nil {
			return "", "", err
		}
		rel = r
	} else {
		r, err := objectRelPath(path)
		if err != nil {
			return "", "", err
		}
		rel = r
	}
	if isStorageRootTarget(rel) {
		return "", "", ErrInvalidObjectPath
	}

	root, err := os.OpenRoot(base)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", ErrFileNotFound
		}
		return "", "", fmt.Errorf("failed to open storage root: %w", err)
	}
	defer root.Close()
	if _, statErr := root.Stat(rel); statErr != nil {
		switch {
		case os.IsNotExist(statErr):
			// 文件尚不存在：至少要求父目录链在根内且存在。用 Stat 而不是
			// OpenRoot，避免为一次校验额外持有一个目录句柄（忘了关闭就是 fd 泄漏）。
			if _, dirErr := root.Stat(filepath.Dir(rel)); dirErr != nil {
				if os.IsNotExist(dirErr) {
					return "", "", ErrFileNotFound
				}
				if isRootEscapeError(dirErr) {
					return "", "", ErrInvalidObjectPath
				}
				return "", "", fmt.Errorf("resolve %q within storage root: %w", path, dirErr)
			}
		case isRootEscapeError(statErr):
			return "", "", ErrInvalidObjectPath
		default:
			// EACCES/EIO 等不是路径逃逸：不能伪装成安全拒绝，否则排障时误导。
			return "", "", fmt.Errorf("resolve %q within storage root: %w", path, statErr)
		}
	}
	return base, rel, nil
}

func (s *LocalStorage) CreateFile(ctx context.Context, path string) (File, error) {
	// 选择存储路径
	basePath, err := s.selectStoragePath()
	if err != nil {
		return nil, err
	}

	// 构建完整路径
	fullPath := filepath.Join(basePath, path)
	dir := filepath.Dir(fullPath)

	// 确保目录存在
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create directory: %w", err)
	}

	// 使用 O_RDWR 而不是 O_WRONLY,因为某些场景(如 MP4 writeTrailer)需要读取文件内容
	file, err := os.OpenFile(fullPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to create file: %w", err)
	}

	return &LocalFile{file}, nil
}

func (s *LocalStorage) OpenFileFromStorageLevel(ctx context.Context, path string, storageLevel int) (File, error) {
	if storageLevel == 0 {
		storageLevel = 1
	}
	fullPath := filepath.Join(s.GetStoragePath(storageLevel), path)
	file, err := os.Open(fullPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open file: %w", err)
	}
	return &LocalFile{file}, nil
}

func (s *LocalStorage) OpenFile(ctx context.Context, path string) (File, error) {
	// 选择存储路径
	basePath, err := s.selectStoragePath()
	if err != nil {
		return nil, err
	}

	// 构建完整路径
	fullPath := filepath.Join(basePath, path)

	// 只读模式打开文件
	file, err := os.Open(fullPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open file: %w", err)
	}
	return &LocalFile{file}, nil
}

// objectRelPath 校验并归一化对象相对路径（词法第一道防线），越界时返回
// ErrInvalidObjectPath。path 来自数据库/API（可被用户影响），任何会逃出
// basePath 的写法都必须在拼接前拒绝。
//
// 判定顺序：空路径 → 绝对路径/盘符 → 清理后为 "." 或以 ".." 开头 →
// 按 Win32 规则复核每个路径段。
func objectRelPath(path string) (string, error) {
	if path == "" {
		return "", ErrInvalidObjectPath
	}
	// 显式分隔符前缀：Windows 上 "/etc/passwd" 等 rooted 路径 IsAbs 为 false。
	if filepath.IsAbs(path) || filepath.VolumeName(path) != "" ||
		strings.HasPrefix(path, "/") || strings.HasPrefix(path, `\`) {
		return "", ErrInvalidObjectPath
	}
	// 先把 "\" 统一成 "/" 再清理：在 Unix 上 filepath.Clean 不把 "\" 当分隔符，
	// "a\..\..\b" 会被误判为普通文件名，从而放过越界路径。
	clean := filepath.Clean(strings.ReplaceAll(path, `\`, "/"))
	if clean == "." || clean == ".." || hasDotDotPrefix(clean) {
		return "", ErrInvalidObjectPath
	}
	// Win32 会裁掉每个路径段末尾的空格与点，于是 ".. " / ".. ." 这类段在
	// 词法上并不是 ".."，内核解析时却等同于父目录。按内核的归一化规则复核。
	// 不能按 "/" 直接 Split：filepath.Clean 在 Windows 上会把分隔符输出成 "\"，
	// 那样整条路径会被当成单个段，中间的 ".. " 就漏检了。
	for _, comp := range strings.FieldsFunc(clean, func(r rune) bool { return r == '/' || r == '\\' }) {
		switch trimmed := strings.TrimRight(comp, " ."); trimmed {
		case "", ".", "..":
			return "", ErrInvalidObjectPath
		}
	}
	return clean, nil
}

// hasDotDotPrefix 报告 p 是否以 "../" 或 "..\" 开头（两种分隔符都查，
// 避免平台差异放过越界路径）。
func hasDotDotPrefix(p string) bool {
	return strings.HasPrefix(p, "../") || strings.HasPrefix(p, `..\`)
}

// isStorageRootTarget 报告根内相对路径 rel 是否指向存储根本身（或其祖先）：
// 空、"."、".."、绝对路径都意味着删除/写入会落在根之外或根上。cwd 作为存储根
// 被允许后，这类目标必须单独拒绝——否则 Delete(".", "") 就可能是整目录操作。
// （objectRelPath/relativeWithin 已经在词法层拒绝同样的输入，这里是入口处的
// 显式复核：安全边界不应只依赖下游实现的一个细节。）
func isStorageRootTarget(rel string) bool {
	switch filepath.Clean(rel) {
	case "", ".", "..":
		return true
	}
	return filepath.IsAbs(rel)
}

// DownloadTo 把本地存储中的对象复制到调用方指定的本地路径。
// 实现 storage.Downloader，供录制多段合并等需要本地文件句柄的场景使用。
// 源路径越界返回 ErrInvalidObjectPath，源文件不存在返回 ErrFileNotFound；
// 失败时删除半成品目标文件。
//
// 主存储直接走本方法；主备两级部署里位于备用目录的段用
// DownloadToFromStorageLevel 指定 storageLevel=2（DownloadTo 等价于 level 1）。
func (s *LocalStorage) DownloadTo(ctx context.Context, path, localPath string) error {
	return s.DownloadToFromStorageLevel(ctx, path, localPath, 1)
}

// DownloadToFromStorageLevel 按存储级别（1=主存储，2=备用存储）选择源目录下载。
// 路径校验与 DownloadTo 一致。
func (s *LocalStorage) DownloadToFromStorageLevel(ctx context.Context, path, localPath string, storageLevel int) error {
	if storageLevel == 0 {
		storageLevel = 1
	}
	basePath := s.GetStoragePath(storageLevel)

	relPath, err := objectRelPath(path)
	if err != nil {
		return err
	}

	// os.Root 把打开操作在内核侧限制在 basePath 内：词法校验拦不住的平台
	// 差异（Win32 对路径段尾部空格/点的归一化）与指向根外的符号链接由它兜底。
	root, err := os.OpenRoot(basePath)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrFileNotFound
		}
		return fmt.Errorf("failed to open storage root: %w", err)
	}
	defer root.Close()

	src, err := root.Open(relPath)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrFileNotFound
		}
		return fmt.Errorf("failed to open source file: %w", err)
	}
	defer src.Close()

	dst, err := os.Create(localPath)
	if err != nil {
		return fmt.Errorf("failed to create local file: %w", err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		os.Remove(localPath)
		return fmt.Errorf("failed to copy file: %w", err)
	}
	if err := dst.Close(); err != nil {
		os.Remove(localPath)
		return fmt.Errorf("failed to close local file: %w", err)
	}
	return nil
}

var _ Downloader = (*LocalStorage)(nil)

// isUnsafeStorageRoot 报告存储根是否为文件系统根（Unix 的 "/" 或 Windows 盘符根）。
//
// cwd 允许作为存储根：registry 在未配置 storage.local 时会隐式注入 "."，v5.3.x
// 的默认部署就是按 cwd 工作的；若在这里拒绝 cwd，默认部署的 /api/record/delete
// 会全部失败、本地合并每场都产生一条存储告警。危险来自把「根自身或其祖先」当
// 删除目标，而不是根本身不够具体——这由 objectRelPath/relativeWithin 对空路径、
// "."、".." 的拒绝以及删除路径全程使用的 os.Root 共同兜住。
func isUnsafeStorageRoot(root string) bool {
	abs, err := filepath.Abs(root)
	if err != nil {
		return true
	}
	clean := filepath.Clean(abs)
	return clean == filepath.Dir(clean) // "/" 或 Windows 盘符根
}

// Delete 删除主存储目录中的对象；等价于 DeleteFromStorageLevel(ctx, path, 1)。
// 删除是不可逆操作：路径同样来自 DB/API，越界时必须拒绝而不是删到 basePath
// 之外（多段合并会用它清理原段对象）。
func (s *LocalStorage) Delete(ctx context.Context, path string) error {
	return s.DeleteFromStorageLevel(ctx, path, 1)
}

// DeleteObject 删除可能以绝对路径或相对路径记录的对象：
//   - 绝对路径（历史数据）：RemoveWithin，仅当其落在主/备存储目录内；
//   - 相对路径：按 storageLevel 区分主/备目录。
//
// API 删除与多段合并删段共用这一入口，避免两处各写一份分支逻辑（E1/E2）。
func (s *LocalStorage) DeleteObject(ctx context.Context, path string, storageLevel int) error {
	if filepath.IsAbs(path) {
		return s.RemoveWithin(path)
	}
	return s.DeleteFromStorageLevel(ctx, path, storageLevel)
}

// DeleteFromStorageLevel 按存储级别（1=主存储，2=备用存储）删除对象。
// 路径校验与 Delete 一致。删除录像的 API 需要区分主/备目录，不能只走
// selectStoragePath。
func (s *LocalStorage) DeleteFromStorageLevel(ctx context.Context, path string, storageLevel int) error {
	if storageLevel == 0 {
		storageLevel = 1
	}
	relPath, err := objectRelPath(path)
	if err != nil {
		return err
	}
	if isStorageRootTarget(relPath) {
		return ErrInvalidObjectPath
	}
	basePath := s.GetStoragePath(storageLevel)
	if isUnsafeStorageRoot(basePath) {
		return ErrInvalidObjectPath
	}
	root, err := os.OpenRoot(basePath)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrFileNotFound
		}
		return fmt.Errorf("failed to open storage root: %w", err)
	}
	defer root.Close()
	return root.Remove(relPath)
}

// relativeWithin 返回 absPath 相对 base 的路径；absPath 不在 base 内时返回
// ErrInvalidObjectPath。绝对路径来自 DB，凡是把它当文件系统路径用的入口
// （删除、主备迁移）都必须先过这一关，否则 DB 一旦被污染就是任意文件操作。
// 用 filepath.Rel 而不是字符串前缀：/x/rec 与 /x/rec2 共享前缀但不同根。
func relativeWithin(base, absPath string) (string, error) {
	absBase, err := filepath.Abs(base)
	if err != nil || isUnsafeStorageRoot(absBase) {
		return "", ErrInvalidObjectPath
	}
	rel, err := filepath.Rel(absBase, absPath)
	if err != nil || rel == ".." || hasDotDotPrefix(rel) || filepath.IsAbs(rel) {
		return "", ErrInvalidObjectPath
	}
	rel = filepath.ToSlash(rel)
	if _, err := objectRelPath(rel); err != nil {
		return "", ErrInvalidObjectPath
	}
	return rel, nil
}

// RemoveWithin 删除绝对路径 p，但仅当其落在本存储的主/备目录内。
// 历史数据可能把绝对路径写入 record_streams.file_path，删除仍须限制在
// 存储目录内——否则 DB 一旦被污染，这个入口就是任意文件删除。
// 路径不在任一存储根内时返回 ErrInvalidObjectPath。
func (s *LocalStorage) RemoveWithin(p string) error {
	for _, base := range []string{s.config.Path, s.config.BackupPath} {
		if base == "" {
			continue
		}
		absBase, err := filepath.Abs(base)
		if err != nil {
			continue
		}
		rel, err := relativeWithin(absBase, p)
		if err != nil {
			continue
		}
		if isStorageRootTarget(rel) {
			// 目标是存储根本身：换下一个根再判，全部不匹配时统一返回
			// ErrInvalidObjectPath。
			continue
		}
		root, err := os.OpenRoot(absBase)
		if err != nil {
			continue
		}
		err = root.Remove(rel)
		root.Close()
		return err
	}
	return ErrInvalidObjectPath
}

func (s *LocalStorage) Exists(ctx context.Context, path string) (bool, error) {
	basePath, err := s.selectStoragePath()
	if err != nil {
		return false, err
	}
	fullPath := filepath.Join(basePath, path)
	_, err = os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *LocalStorage) GetSize(ctx context.Context, path string) (int64, error) {
	basePath, err := s.selectStoragePath()
	if err != nil {
		return 0, err
	}
	fullPath := filepath.Join(basePath, path)
	info, err := os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, ErrFileNotFound
		}
		return 0, err
	}
	return info.Size(), nil
}

func (s *LocalStorage) GetURL(ctx context.Context, path string) (string, error) {
	basePath, err := s.selectStoragePath()
	if err != nil {
		return "", err
	}
	// 本地存储返回完整文件路径
	return filepath.Join(basePath, path), nil
}

func (s *LocalStorage) List(ctx context.Context, prefix string) ([]FileInfo, error) {
	basePath, err := s.selectStoragePath()
	if err != nil {
		return nil, err
	}
	searchPath := filepath.Join(basePath, prefix)
	var files []FileInfo

	err = filepath.Walk(searchPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if !info.IsDir() {
			relPath, err := filepath.Rel(searchPath, path)
			if err != nil {
				return err
			}

			files = append(files, FileInfo{
				Name:         relPath,
				Size:         info.Size(),
				LastModified: info.ModTime(),
			})
		}
		return nil
	})

	return files, err
}

func (s *LocalStorage) Close() error {
	// 本地存储无需关闭连接
	return nil
}

// SetDB 设置数据库连接
func (s *LocalStorage) SetDB(db *gorm.DB) {
	s.db = db
}

// SetLogger 设置日志记录器（需注入 slog，才能写入 logrotate 的 logs/）
func (s *LocalStorage) SetLogger(logger *slog.Logger) {
	s.logger = logger
}

// SetGlobalThreshold 设置全局磁盘使用率阈值
func (s *LocalStorage) SetGlobalThreshold(threshold float64) {
	s.globalThreshold = threshold
}

// logInfo 安全输出 Info 日志（logger 未注入时静默跳过）
func (s *LocalStorage) logInfo(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Info(msg, args...)
	}
}

// logWarn 安全输出 Warn 日志（logger 未注入时静默跳过）
func (s *LocalStorage) logWarn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
	}
}

// SetFilePathPattern 设置文件路径模式（用于数据库查询）
func (s *LocalStorage) SetFilePathPattern(pattern string) {
	s.config.FilePathPattern = pattern
}

// getDiskUsagePercent 获取指定路径的磁盘使用率百分比
func (s *LocalStorage) getDiskUsagePercent(path string) float64 {
	d, err := disk.Usage(path)
	if err != nil || d == nil {
		return 0
	}
	return d.UsedPercent
}

// getEffectiveThreshold 获取有效的磁盘使用率阈值（本地配置优先，0 则使用全局）
func (s *LocalStorage) getEffectiveThreshold(localPercent int) float64 {
	if localPercent > 0 {
		return float64(localPercent)
	}
	return s.globalThreshold
}

// CheckAndManageStorage 检查并管理存储空间（迁移或删除文件）
func (s *LocalStorage) CheckAndManageStorage() error {
	if s.db == nil {
		return fmt.Errorf("database connection not set")
	}

	// 获取有效阈值
	primaryThreshold := s.getEffectiveThreshold(s.config.OverwritePercent)
	backupThreshold := s.getEffectiveThreshold(s.config.BackupOverwritePercent)

	// 检查主存储使用率
	primaryUsage := s.getDiskUsagePercent(s.config.Path)

	// 打印当前存储配置和使用情况
	s.logInfo("CheckAndManageStorage",
		"path", s.config.Path,
		"backupPath", s.config.BackupPath,
		"overwritePercent", s.config.OverwritePercent,
		"backupOverwritePercent", s.config.BackupOverwritePercent,
		"globalThreshold", s.globalThreshold)
	s.logInfo("CheckAndManageStorage", "primaryUsage", primaryUsage, "primaryThreshold", primaryThreshold)

	// 主存储管理：循环处理直到低于阈值
	if primaryThreshold > 0 {
		for primaryUsage >= primaryThreshold {
			s.logInfo("Primary storage exceeded threshold", "usage", primaryUsage, "threshold", primaryThreshold)

			if s.config.BackupPath != "" {
				// 有备用存储：迁移一个文件
				s.logInfo("Action", "action", "migrating one file to backup storage")
				if err := s.migrateOneFile(); err != nil {
					if err.Error() == "query record failed: record not found" {
						s.logInfo("No more files to migrate, stopping")
						break
					}
					s.logWarn("Migrate file failed, continuing to next file", "err", err)
					// 继续处理下一个文件（已在 migrateOneFile 中软删除失败的记录）
				}
			} else {
				// 无备用存储：删除一个文件
				s.logInfo("Action", "action", "deleting one file from primary storage")
				if err := s.deleteOldestFiles(s.config.Path); err != nil {
					if err.Error() == "query oldest record failed: record not found" {
						s.logInfo("No more files to delete, stopping")
						break
					}
					s.logWarn("Delete file failed, continuing to next file", "err", err)
					// 继续处理下一个文件（已在 deleteOldestFiles 中软删除失败的记录）
				}
			}

			// 重新检查磁盘使用率
			primaryUsage = s.getDiskUsagePercent(s.config.Path)
			s.logInfo("Primary storage after operation", "usage", primaryUsage)

			// 避免无限循环
			time.Sleep(100 * time.Millisecond)
		}
		s.logInfo("Primary storage OK", "usage", primaryUsage, "threshold", primaryThreshold)
	}

	// 备用存储管理：循环处理直到低于阈值
	if s.config.BackupPath != "" && backupThreshold > 0 {
		backupUsage := s.getDiskUsagePercent(s.config.BackupPath)
		s.logInfo("CheckAndManageStorage", "backupUsage", backupUsage, "backupThreshold", backupThreshold)

		for backupUsage >= backupThreshold {
			s.logInfo("Backup storage exceeded threshold", "usage", backupUsage, "threshold", backupThreshold)
			s.logInfo("Action", "action", "deleting one file from backup storage")

			if err := s.deleteOldestFiles(s.config.BackupPath); err != nil {
				if err.Error() == "query oldest record failed: record not found" {
					s.logInfo("No more files to delete, stopping")
					break
				}
				s.logWarn("Delete file failed, continuing to next file", "err", err)
				// 继续处理下一个文件（已在 deleteOldestFiles 中软删除失败的记录）
			}

			// 重新检查磁盘使用率
			backupUsage = s.getDiskUsagePercent(s.config.BackupPath)
			s.logInfo("Backup storage after operation", "usage", backupUsage)

			// 避免无限循环
			time.Sleep(100 * time.Millisecond)
		}
		s.logInfo("Backup storage OK", "usage", backupUsage, "threshold", backupThreshold)
	}

	return nil
}

// migrateOneFile 迁移一个最旧的文件到备用存储
func (s *LocalStorage) migrateOneFile() error {
	if s.config.BackupPath == "" {
		return fmt.Errorf("backup path not configured")
	}

	// 查询主存储中最旧的一个文件（storage_level=1 表示主存储）
	var record RecordFile
	err := s.db.Where("storage_level = ?", 1).
		Where("storage_type = ?", "local").
		//Where("type = ?", "mp4").
		Where("end_time IS NOT NULL").
		Order("end_time ASC").
		First(&record).Error

	if err != nil {
		return fmt.Errorf("query record failed: %w", err)
	}

	// 迁移文件
	err = s.migrateFile(&record)
	if err != nil {
		// 迁移失败，软删除数据库记录，避免永远卡在这个文件上
		s.logWarn("migrateOneFile - migration failed, soft deleting record",
			"filePath", record.FilePath, "id", record.ID, "err", err)
		if deleteErr := s.db.Delete(&record).Error; deleteErr != nil {
			s.logWarn("migrateOneFile - failed to soft delete record", "err", deleteErr)
		}
		return err
	}

	return nil
}

// migrateFile 迁移单个文件
func (s *LocalStorage) migrateFile(record *RecordFile) error {
	s.logInfo("migrateFile - migrating file",
		"filePath", record.FilePath, "id", record.ID, "storageLevel", record.StorageLevel, "toLevel", 2)

	// 构建源文件和目标文件的绝对路径。路径来自 DB，必须先经校验：
	// 绝对路径只允许落在主存储根内，相对路径不允许含 ".."。
	var relPath string
	if filepath.IsAbs(record.FilePath) {
		s.logWarn("migrateFile - file_path is absolute, this should not happen")
		rel, err := relativeWithin(s.config.Path, record.FilePath)
		if err != nil {
			return fmt.Errorf("refuse to migrate file outside storage dir: %w", err)
		}
		relPath = rel
	} else {
		rel, err := objectRelPath(record.FilePath)
		if err != nil {
			return fmt.Errorf("refuse to migrate invalid file path: %w", err)
		}
		relPath = rel
	}
	if s.config.BackupPath == "" {
		return fmt.Errorf("backup path is not configured")
	}
	srcPath := filepath.Join(s.config.Path, relPath)
	destPath := filepath.Join(s.config.BackupPath, relPath)
	destDir := filepath.Dir(destPath)

	s.logInfo("migrateFile - paths", "source", srcPath, "destination", destPath)

	// 确保目标目录存在
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("create dest directory failed: %w", err)
	}

	// 尝试使用 os.Rename（同磁盘快速移动）
	err := os.Rename(srcPath, destPath)
	if err != nil {
		// 跨磁盘移动，需要复制后删除
		s.logInfo("migrateFile - cross-disk migration, using copy and remove")
		if err := s.copyAndRemove(srcPath, destPath); err != nil {
			return fmt.Errorf("copy and remove failed: %w", err)
		}
	}

	// 更新数据库记录（file_path 保持相对路径不变，只更新 storage_level）
	err = s.db.Model(record).
		Updates(map[string]interface{}{
			"storage_level": 2, // 2 表示备用存储
		}).Error

	if err != nil {
		return fmt.Errorf("update database failed: %w", err)
	}

	s.logInfo("migrateFile - successfully migrated and updated database", "id", record.ID)

	return nil
}

// copyAndRemove 复制文件并删除源文件（用于跨磁盘迁移）
func (s *LocalStorage) copyAndRemove(src, dst string) error {
	// 打开源文件
	srcFile, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source file failed: %w", err)
	}
	defer srcFile.Close()

	// 创建目标文件
	dstFile, err := os.Create(dst)
	if err != nil {
		return fmt.Errorf("create dest file failed: %w", err)
	}
	defer dstFile.Close()

	// 复制内容
	if _, err := io.Copy(dstFile, srcFile); err != nil {
		return fmt.Errorf("copy file failed: %w", err)
	}

	// 同步到磁盘
	if err := dstFile.Sync(); err != nil {
		return fmt.Errorf("sync file failed: %w", err)
	}

	// 删除源文件
	if err := os.Remove(src); err != nil {
		return fmt.Errorf("remove source file failed: %w", err)
	}

	return nil
}

// deleteOldestFiles 删除指定路径下最旧的文件（优先删除非重要录像）
func (s *LocalStorage) deleteOldestFiles(path string) error {
	// 判断是主存储还是备用存储
	storageLevel := 1 // 默认主存储
	if path == s.config.BackupPath {
		storageLevel = 2 // 备用存储
	}

	s.logInfo("deleteOldestFiles", "path", path, "storageLevel", storageLevel)

	// 查询该存储级别下最旧的文件（record_level != 'high' 表示非重要录像）
	var record RecordFile
	err := s.db.Where("storage_type = ?", "local").
		//Where("type = ?", "mp4").
		Where("storage_level = ?", storageLevel).
		Where("record_level != ?", "high").
		Where("end_time IS NOT NULL").
		Order("end_time ASC").
		First(&record).Error

	if err != nil {
		return fmt.Errorf("query oldest record failed: %w", err)
	}

	s.logInfo("deleteOldestFiles - deleting file",
		"filePath", record.FilePath, "id", record.ID, "storageLevel", record.StorageLevel)

	// 删除文件：路径来自 DB，必须经与 Delete 相同的校验，否则清理循环会
	// 变成任意文件删除（绝对路径）、或删到存储根之外（相对路径含 ".."）。
	var fileDeleteErr error
	if filepath.IsAbs(record.FilePath) {
		s.logInfo("deleteOldestFiles - file_path is absolute, validating containment")
		fileDeleteErr = s.RemoveWithin(record.FilePath)
	} else {
		fileDeleteErr = s.DeleteFromStorageLevel(context.Background(), record.FilePath, storageLevel)
	}
	if fileDeleteErr != nil && !os.IsNotExist(fileDeleteErr) {
		// 文件删除失败，记录错误日志
		s.logWarn("deleteOldestFiles - remove file failed, will soft delete record anyway", "err", fileDeleteErr)
	}

	// 删除数据库记录（软删除）
	// 即使文件删除失败，也要删除数据库记录，避免永远卡在这个文件上
	if err := s.db.Delete(&record).Error; err != nil {
		s.logWarn("deleteOldestFiles - soft delete record failed", "err", err)
		return fmt.Errorf("delete database record failed: %w", err)
	}

	s.logInfo("deleteOldestFiles - successfully deleted file and record", "id", record.ID)

	return nil
}

// LocalFile 封装 *os.File 以实现 File 接口（包括 SetMetadata）
type LocalFile struct {
	*os.File
}

// SetMetadata 本地存储无需元数据，提供空实现以满足 File 接口。
func (f *LocalFile) SetMetadata(key, value string) {}

// Discard 关闭句柄并删除目标文件（本地存储没有上传阶段，Close 也只是关句柄）。
// 实现 storage.Discarder，供低于最小时长的录像片段整段丢弃。可重复调用。
func (f *LocalFile) Discard() error {
	if f.File == nil {
		return nil
	}
	name := f.File.Name()
	closeErr := f.File.Close()
	f.File = nil
	var rmErr error
	if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
		rmErr = err
	}
	// 两者都要保留：Close 失败时 Remove 在 Windows 上也必然失败，只留一个
	// 会把另一个的真实原因藏起来。
	return errors.Join(closeErr, rmErr)
}

var _ Discarder = (*LocalFile)(nil)

// LocalFd 返回 LocalFile 的底层文件句柄。
// 实现 storage.RangeInserter，供 MP4 trailer 用 fallocate 原地插 moov。
func (f *LocalFile) LocalFd() *os.File { return f.File }

var _ RangeInserter = (*LocalFile)(nil)

// FinalizeFromTemp 用 srcPath 指向的完整文件替换本地目标文件。
// 优先用 os.Rename（同盘移动，零数据写入）；跨设备时回退到复制+删除。
// 实现 storage.TempFileFinalizer，供 mp4 trailer 重写消除全量回拷。
//
// 注意：本方法一开始即关闭 f.File。若 rename 与跨设备复制均失败而返回 error，
// f.File 会停留在已关闭的句柄上——调用方应在 FinalizeFromTemp 失败后丢弃本 File、
// 不再使用（mp4 record.go 即如此：失败后置 t.file=nil）。
func (f *LocalFile) FinalizeFromTemp(srcPath string) error {
	destPath := f.File.Name()
	// 关闭目标文件当前句柄：录制阶段写入的旧内容会被 src 整体取代。
	if err := f.File.Close(); err != nil {
		return fmt.Errorf("close dest before finalize: %w", err)
	}
	// rename 前先把 src 数据块 fsync 落盘：rename 只持久化目录项,不保证文件
	// 内容已回写；否则断电窗口内 destPath 存在但内容为空/坏块(有 DB 记录、文件却坏)。
	if src, openErr := os.OpenFile(srcPath, os.O_RDWR, 0); openErr == nil {
		syncErr := src.Sync()
		src.Close()
		if syncErr != nil {
			return fmt.Errorf("sync src before finalize: %w", syncErr)
		}
	}
	if err := os.Rename(srcPath, destPath); err != nil {
		// 跨设备（如 /tmp 与录像目录不同挂载点）：复制后删除源。
		if copyErr := copyFileContents(srcPath, destPath); copyErr != nil {
			return fmt.Errorf("cross-device finalize: %w", copyErr)
		}
		os.Remove(srcPath)
	}
	// rename 后 fsync 父目录,持久化目录项本身(best-effort,失败不阻断)。
	if dir, openErr := os.Open(filepath.Dir(destPath)); openErr == nil {
		dir.Sync()
		dir.Close()
	}
	// 重新打开目标文件，使后续 Close() 仍然有效。
	reopened, err := os.OpenFile(destPath, os.O_RDWR, 0644)
	if err != nil {
		return fmt.Errorf("reopen dest after finalize: %w", err)
	}
	f.File = reopened
	return nil
}

// copyFileContents 把 src 内容完整复制到 dst（含 fsync），用于跨设备 finalize。
func copyFileContents(src, dst string) error {
	return copyFileContentsThrough(src, dst, nil)
}

// copyFileContentsThrough 是 copyFileContents 的可注入读包装版本。wrap 非 nil
// 时源文件的读经过它（跨设备 spill 拷贝借此受上传读限速约束）。
func copyFileContentsThrough(src, dst string, wrap func(io.ReadSeeker) io.Reader) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	defer out.Close()
	var r io.Reader = in
	if wrap != nil {
		r = wrap(in)
	}
	if _, err := io.Copy(out, r); err != nil {
		return err
	}
	return out.Sync()
}

func init() {
	Factory["local"] = func(config any) (Storage, error) {
		return NewLocalStorage(config)
	}
}
