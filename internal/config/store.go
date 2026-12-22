package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// timeNow 与 renameFile 可在测试中替换，用于确定性的备份命名与故障注入。
var (
	timeNow    = time.Now
	renameFile = os.Rename
)

// Load 读取并规范化配置文件。
//
//   - 文件不存在：返回 Default(), "", nil，不创建文件。
//   - 文件存在且是合法 JSON 对象：以 Default() 为底反序列化（因此缺失的
//     preview_visible 保持 true，显式 false 也被保留；缺失的 quick_access
//     得到空映射），再规范化；返回配置、空提示、nil。
//   - 文件存在但内容损坏（空文件、非 JSON、类型错误、顶层不是对象等）：
//     尽力把原文件改名备份为同目录的 <path>.corrupt-<UTC 时间戳>（冲突时加
//     数字后缀；改名失败则退回复制原字节后删除原文件），返回 Default()、
//     MsgConfigUnreadable、nil。备份失败也继续，不 panic，提示不含文件内容。
//     备份成功后原路径不再存在，再次 Load 得到干净默认值且无提示。
//   - 文件存在但无法读取（权限、路径是目录等）：返回 Default()、
//     MsgConfigUnreadable、该读取错误。
func Load(path string) (Config, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Default(), "", nil
		}
		return Default(), MsgConfigUnreadable, err
	}

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		// 顶层必须是 JSON 对象；空文件、null、数组等一律按损坏处理。
		_ = backupCorrupt(path, data)
		return Default(), MsgConfigUnreadable, nil
	}

	cfg := Default()
	if err := json.Unmarshal(trimmed, &cfg); err != nil {
		_ = backupCorrupt(path, data)
		return Default(), MsgConfigUnreadable, nil
	}
	return Normalize(cfg), "", nil
}

// Save 规范化 cfg 后把 JSON 写入 path。
//
// 编码使用 json.MarshalIndent(cfg, "", "  ") 并追加换行；随后在目标目录
// 创建 0600 的随机临时文件，写入、Sync、Close 后原子重命名替换目标
// （Windows 上同样覆盖已有文件）。父目录不存在时以 0700 创建。任何一步
// 失败都会关闭并删除临时文件，且不会破坏原有目标文件。结构中没有秘密
// 字段，因此不会写出密码、口令或私钥内容。
func Save(path string, cfg Config) error {
	normalized := Normalize(cfg)
	encoded, err := json.MarshalIndent(normalized, "", "  ")
	if err != nil {
		return fmt.Errorf("编码配置失败：%w", err)
	}
	encoded = append(encoded, '\n')
	return writeFileAtomic(path, encoded)
}

// writeFileAtomic 通过同目录临时文件 + 原子重命名写入数据。重命名复用包内的
// renameFile 钩子，便于测试确定性地注入替换失败。
func writeFileAtomic(path string, data []byte) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("配置保存路径为空")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建配置目录失败：%w", err)
	}

	f, err := os.CreateTemp(dir, ".lfl-config-*.tmp")
	if err != nil {
		return fmt.Errorf("创建配置临时文件失败：%w", err)
	}
	tmpName := f.Name()
	closed := false
	committed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()

	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("设置配置临时文件权限失败：%w", err)
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("写入配置临时文件失败：%w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("同步配置临时文件失败：%w", err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return fmt.Errorf("关闭配置临时文件失败：%w", err)
	}
	if err := renameFile(tmpName, path); err != nil {
		return fmt.Errorf("替换配置文件失败：%w", err)
	}
	committed = true
	return nil
}

// backupStampLayout 是损坏配置备份文件名中的 UTC 时间戳格式。
const backupStampLayout = "20060102T150405.000000000Z"

// backupCorrupt 尽力把损坏的配置原样移到同目录的备份文件；改名不可用时
// 退回“复制原字节 + 删除原文件”。成功时原路径被移走，失败时保留原状。
func backupCorrupt(path string, data []byte) error {
	stamp := timeNow().UTC().Format(backupStampLayout)
	base := path + ".corrupt-" + stamp

	if candidate, ok := reserveBackupName(base); ok {
		if err := renameFile(path, candidate); err == nil {
			return nil
		}
	}

	candidate, ok := reserveBackupName(base)
	if !ok {
		return errors.New("没有可用的损坏配置备份文件名")
	}
	f, err := os.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("创建损坏配置备份失败：%w", err)
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(candidate)
		return fmt.Errorf("写入损坏配置备份失败：%w", werr)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("移除损坏配置失败：%w", err)
	}
	return nil
}

// reserveBackupName 在 base 未被占用时返回 base，否则依次尝试 base-1 …
// base-99。占用判断与后续写入之间的竞争在本应用的本地单进程场景下可忽略。
func reserveBackupName(base string) (string, bool) {
	for i := 0; i < 100; i++ {
		candidate := base
		if i > 0 {
			candidate = fmt.Sprintf("%s-%d", base, i)
		}
		if _, err := os.Lstat(candidate); errors.Is(err, fs.ErrNotExist) {
			return candidate, true
		}
	}
	return "", false
}
