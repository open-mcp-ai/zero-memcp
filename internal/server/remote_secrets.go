package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
)

// HTTP token 的存放与 SSH 私钥分开：
//
// 私钥是 key（有格式、有用途），token 是任意字符串（GitHub 的 PAT 可能很长，
// 也可能只是个随机串）。混在一个目录里会让「这是私钥还是口令」
// 只能靠文件名猜，而猜错的后果是拿一段 token 去当私钥解析。

func (s *Server) secretDir() string { return filepath.Join(s.dataDir, "system", "secrets") }

func (s *Server) putSecret(name, value string) error {
	if err := config.ValidateSSHKeyName(name); err != nil {
		return err
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return errors.New("token is empty")
	}
	if strings.ContainsAny(value, "\r\n") {
		return errors.New("token cannot contain newlines")
	}
	if len(value) > 8<<10 {
		return errors.New("token is too long (maximum 8 KiB)")
	}
	if err := os.MkdirAll(s.secretDir(), 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(s.secretDir())
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("secret directory must be a non-symlink directory")
	}
	if err := os.Chmod(s.secretDir(), 0o700); err != nil {
		return err
	}
	path := filepath.Join(s.secretDir(), name)
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("token %q already exists; run remote-secret delete before rotating it", name)
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(s.secretDir(), ".secret-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(value + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return syncDirectory(s.secretDir())
}

func (s *Server) listSecrets() ([]string, error) {
	entries, err := os.ReadDir(s.secretDir())
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		names = append(names, e.Name())
	}
	return names, nil
}

func (s *Server) deleteSecret(name string) error {
	if err := config.ValidateSSHKeyName(name); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.secretDir(), name)); err != nil {
		return err
	}
	return nil
}

func (s *Server) readSecret(name string) (string, error) {
	if err := config.ValidateSSHKeyName(name); err != nil {
		return "", err
	}
	path := filepath.Join(s.secretDir(), name)
	st, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("token must be a regular file")
	}
	if permsVerifiable() && st.Mode().Perm() != 0o600 {
		// 权限位不是 0600 时，先看这个文件所在的文件系统是否真的执行权限位。
		//
		// Linux 容器读 Windows 宿主的 bind mount（9p / virtiofs / cifs）时，
		// mode 恒为 0777 且 chmod 返回 EPERM——权限由宿主 ACL 决定，
		// 容器里无论怎么做都凑不出 0600。照搬 Unix 判断的结果是
		// 「容器 + Windows 宿主」这个组合下 remote 推送永远用不了，
		// 而报错叫人去 chmod 一个改不动的文件。
		if fsEnforcesPerms(path) {
			return "", fmt.Errorf("token permissions are not 0600: %04o", st.Mode().Perm())
		}
		s.logf("remote-secret: %s 的权限是 %04o，但所在文件系统（bind mount）不执行 POSIX 权限位；"+
			"按宿主 ACL 为准，跳过 0600 检查", name, st.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// execRemoteSecret 管理 HTTP 推送用的 token。token 永不回显。
func (s *Server) execRemoteSecret(rest string, c Caller) (TermResult, error) {
	if err := s.requireRootGlobal(c, 'w'); err != nil {
		return TermResult{}, err
	}
	rest = strings.TrimSpace(rest)
	if rest == "" || rest == "list" {
		names, err := s.listSecrets()
		if err != nil {
			return TermResult{}, err
		}
		return TermResult{Text: strings.Join(names, "\n"), Structured: map[string]any{"secrets": names}}, nil
	}
	if strings.HasPrefix(rest, "put ") {
		arg := strings.TrimSpace(strings.TrimPrefix(rest, "put"))
		id, payload, ok := strings.Cut(arg, "--")
		if !ok {
			return TermResult{}, errors.New("usage: remote-secret put <name> -- $TOKEN")
		}
		id = strings.TrimSpace(id)
		payload = strings.TrimSpace(restorePayload(strings.TrimPrefix(payload, " ")))
		if err := s.putSecret(id, payload); err != nil {
			return TermResult{}, err
		}
		return TermResult{Text: fmt.Sprintf("token %q saved securely; contents are not echoed", id), Structured: map[string]any{"ok": true, "name": id}}, nil
	}
	fields := strings.Fields(rest)
	if len(fields) == 2 && (fields[0] == "delete" || fields[0] == "rm") {
		if err := s.deleteSecret(fields[1]); err != nil {
			return TermResult{}, err
		}
		return TermResult{Text: fmt.Sprintf("token %q deleted", fields[1]), Structured: map[string]any{"ok": true, "deleted": fields[1]}}, nil
	}
	return TermResult{}, errors.New("usage: remote-secret list | put <name> -- $TOKEN | delete <name>")
}

// optionalSecret 读出可选的凭证：没声明就匿名，声明了但读不出来就报错。
//
// 这个区分很重要：匿名拉公开仓库是正常用法，而「声明了 token 却读不到」
// 是配置错误——两者都退回匿名的话，一个拼错的 secret 名会变成
// 「远端说 404」，让人查半天网络。
func (s *Server) optionalSecret(name, field string) (string, error) {
	if name == "" {
		return "", nil
	}
	token, err := s.readSecret(name)
	if err != nil {
		return "", fmt.Errorf("read %s %q: %w", field, name, err)
	}
	return token, nil
}
