// Command verify exercises tools/testsftp through the product's real
// internal/remote/sftpfs client, plus a raw SSH/SFTP client for checks that
// the read-only product client deliberately cannot perform (write rejection,
// exec/shell rejection, host key mismatch).
//
// It is a local acceptance helper and never modifies the fixture files.
package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"image/png"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

func tempBase() string {
	if v := strings.TrimSpace(os.Getenv("TEMP")); v != "" {
		return v
	}
	return os.TempDir()
}

type checker struct {
	pass, fail, skipped int
}

func (c *checker) ok(name string) {
	c.pass++
	fmt.Printf("[PASS] %s\n", name)
}

func (c *checker) check(cond bool, name, detail string) bool {
	if cond {
		c.ok(name)
		return true
	}
	c.fail++
	if detail != "" {
		fmt.Printf("[FAIL] %s: %s\n", name, detail)
	} else {
		fmt.Printf("[FAIL] %s\n", name)
	}
	return false
}

func (c *checker) skip(name, reason string) {
	c.skipped++
	fmt.Printf("[SKIP] %s (%s)\n", name, reason)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func localPath(root, remotePath string) string {
	return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(remotePath, "/")))
}

// readAll consumes an sftpfs.Reader through ReadAt using a non-power-of-two
// buffer so offsets do not line up with SFTP packet sizes.
func readAll(ctx context.Context, client *sftpfs.Client, remotePath string) ([]byte, error) {
	r, err := client.Open(ctx, remotePath)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var out bytes.Buffer
	buf := make([]byte, 37*1024+11)
	var off int64
	for {
		n, err := r.ReadAt(buf, off)
		if n > 0 {
			out.Write(buf[:n])
			off += int64(n)
		}
		if errors.Is(err, io.EOF) {
			return out.Bytes(), nil
		}
		if err != nil {
			return nil, fmt.Errorf("ReadAt offset %d: %w", off, err)
		}
		if n == 0 {
			return nil, fmt.Errorf("ReadAt offset %d: %w", off, io.ErrNoProgress)
		}
	}
}

func findEntry(entries []remote.Entry, name string) (remote.Entry, bool) {
	for _, e := range entries {
		if e.Name == name {
			return e, true
		}
	}
	return remote.Entry{}, false
}

// checkDir compares one remote listing with the physical fixture directory.
// It also checks POSIX paths, sorting and lstat-style symlink reporting.
func checkDir(c *checker, ctx context.Context, client *sftpfs.Client, root, remoteDir string) ([]remote.Entry, bool) {
	entries, err := client.List(ctx, remoteDir)
	if !c.check(err == nil, "List "+remoteDir, fmt.Sprintf("error=%v", err)) {
		return nil, false
	}
	localDir := localPath(root, remoteDir)
	localEntries, err := os.ReadDir(localDir)
	if err != nil {
		c.check(false, "local fixture dir "+localDir, err.Error())
		return entries, false
	}
	c.check(len(entries) == len(localEntries), fmt.Sprintf("List %s entry count=%d matches fixture", remoteDir, len(entries)),
		fmt.Sprintf("remote=%d local=%d", len(entries), len(localEntries)))
	sorted := sort.SliceIsSorted(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	c.check(sorted, "List "+remoteDir+" sorted by name", "")
	allGood := true
	for _, le := range localEntries {
		name := le.Name()
		re, ok := findEntry(entries, name)
		if !ok {
			allGood = false
			c.check(false, "List "+remoteDir+" contains "+name, "missing remotely")
			continue
		}
		wantPath := "/" + name
		if remoteDir != "/" {
			wantPath = strings.TrimSuffix(remoteDir, "/") + "/" + name
		}
		if re.Path != wantPath {
			allGood = false
			c.check(false, "entry path "+wantPath, "got "+re.Path)
		}
		if strings.ContainsAny(re.Path, "\\:") || strings.ContainsRune(re.Path, 0) {
			allGood = false
			c.check(false, "entry path is virtual POSIX "+wantPath, "got "+re.Path)
		}
		li, err := os.Lstat(filepath.Join(localDir, name))
		if err != nil {
			allGood = false
			c.check(false, "local lstat "+name, err.Error())
			continue
		}
		switch {
		case li.Mode()&os.ModeSymlink != 0:
			if !re.IsSymlink || re.Type != "symlink" || re.IsDir {
				allGood = false
				c.check(false, "entry "+wantPath+" lstat symlink semantics", fmt.Sprintf("got type=%s isDir=%v isSymlink=%v", re.Type, re.IsDir, re.IsSymlink))
			}
		case li.IsDir():
			if !re.IsDir || re.Type != "dir" || re.IsSymlink {
				allGood = false
				c.check(false, "entry "+wantPath+" dir semantics", fmt.Sprintf("got type=%s isDir=%v isSymlink=%v", re.Type, re.IsDir, re.IsSymlink))
			}
		default:
			if re.IsDir || re.Type != "file" || re.IsSymlink || re.Size != li.Size() {
				allGood = false
				c.check(false, "entry "+wantPath+" file metadata", fmt.Sprintf("got type=%s size=%d isDir=%v isSymlink=%v want size=%d", re.Type, re.Size, re.IsDir, re.IsSymlink, li.Size()))
			}
		}
	}
	if allGood {
		c.ok(fmt.Sprintf("List %s names, POSIX paths, types and sizes match fixture", remoteDir))
	}
	return entries, allGood
}

func snapshotTree(root string) (map[string]string, error) {
	snap := make(map[string]string)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			snap["L:"+rel] = target
		case info.IsDir():
			snap["D:"+rel] = strconv.FormatInt(info.ModTime().UnixNano(), 10)
		default:
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			snap["F:"+rel] = fmt.Sprintf("%d:%s", info.Size(), sha256Hex(data))
		}
		return nil
	})
	return snap, err
}

func checkRandomRead(c *checker, ctx context.Context, client *sftpfs.Client, remotePath string, local []byte) {
	r, err := client.Open(ctx, remotePath)
	if !c.check(err == nil, "Open "+remotePath+" for random ReadAt", fmt.Sprintf("error=%v", err)) {
		return
	}
	defer r.Close()
	if len(local) > 160 {
		const off, n = 100, 48
		buf := make([]byte, n)
		got, err := r.ReadAt(buf, off)
		c.check(err == nil && got == n && bytes.Equal(buf, local[off:off+n]),
			fmt.Sprintf("ReadAt %s offset=100 len=48 matches local bytes", remotePath), fmt.Sprintf("n=%d err=%v", got, err))
	}
	if len(local) > 20 {
		off := int64(len(local) - 10)
		buf := make([]byte, 50)
		got, err := r.ReadAt(buf, off)
		c.check(errors.Is(err, io.EOF) && bytes.Equal(buf[:got], local[off:]),
			fmt.Sprintf("ReadAt %s crossing EOF returns tail + io.EOF", remotePath), fmt.Sprintf("n=%d err=%v", got, err))
	}
	got, err := r.ReadAt(make([]byte, 16), int64(len(local)))
	c.check(errors.Is(err, io.EOF) && got == 0,
		fmt.Sprintf("ReadAt %s at exact EOF returns 0, io.EOF", remotePath), fmt.Sprintf("n=%d err=%v", got, err))
	negativeOK := false
	if _, err := r.ReadAt(make([]byte, 1), -1); err != nil && remote.KindOf(err) == remote.KindOther {
		negativeOK = true
	}
	c.check(negativeOK, "ReadAt "+remotePath+" negative offset rejected", "")
}

func rawWriteChecks(c *checker, addr, user, password, root string) {
	before, err := snapshotTree(root)
	if !c.check(err == nil, "snapshot fixture tree before write-denial tests", fmt.Sprintf("%v", err)) {
		return
	}

	sshCfg := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.Password(password)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // loopback fixture; sftpfs.Dial tested strict verification above
		Timeout:         8 * time.Second,
	}
	sshClient, err := ssh.Dial("tcp", addr, sshCfg)
	if !c.check(err == nil, "raw SSH client connected for write-denial tests", fmt.Sprintf("%v", err)) {
		return
	}
	defer sshClient.Close()

	raw, err := sftp.NewClient(sshClient)
	if !c.check(err == nil, "raw SFTP subsystem initialized", fmt.Sprintf("%v", err)) {
		return
	}

	rp, rpErr := raw.RealPath("/")
	c.check(rpErr == nil && rp == "/", "raw sftp RealPath(\"/\") == \"/\"", fmt.Sprintf("got %q err=%v", rp, rpErr))

	denyFile := func(name string, fn func() (*sftp.File, error)) {
		f, err := fn()
		if f != nil {
			_ = f.Close()
		}
		c.check(err != nil, "write denied: "+name, fmt.Sprintf("unexpectedly succeeded or wrong error: %v", err))
	}
	deny := func(name string, fn func() error) {
		err := fn()
		c.check(err != nil, "write denied: "+name, fmt.Sprintf("unexpectedly succeeded or wrong error: %v", err))
	}

	denyFile("Create(/home/viewer/should-not-exist.txt)", func() (*sftp.File, error) {
		return raw.Create("/home/viewer/should-not-exist.txt")
	})
	denyFile("OpenFile(O_WRONLY) on notes.txt", func() (*sftp.File, error) {
		return raw.OpenFile("/home/viewer/notes.txt", os.O_WRONLY)
	})
	denyFile("OpenFile(O_RDWR) on notes.txt", func() (*sftp.File, error) {
		return raw.OpenFile("/home/viewer/notes.txt", os.O_RDWR)
	})
	denyFile("OpenFile(O_WRONLY|O_APPEND) on notes.txt", func() (*sftp.File, error) {
		return raw.OpenFile("/home/viewer/notes.txt", os.O_WRONLY|os.O_APPEND)
	})
	denyFile("OpenFile(O_WRONLY|O_TRUNC) on notes.txt", func() (*sftp.File, error) {
		return raw.OpenFile("/home/viewer/notes.txt", os.O_WRONLY|os.O_TRUNC)
	})
	denyFile("OpenFile(O_RDWR|O_CREATE) on new file", func() (*sftp.File, error) {
		return raw.OpenFile("/home/viewer/should-not-exist-2.txt", os.O_RDWR|os.O_CREATE)
	})
	denyFile("OpenFile(O_RDONLY|O_CREATE) on notes.txt", func() (*sftp.File, error) {
		return raw.OpenFile("/home/viewer/notes.txt", os.O_RDONLY|os.O_CREATE)
	})
	deny("Mkdir(/home/viewer/should-not-exist-dir)", func() error {
		return raw.Mkdir("/home/viewer/should-not-exist-dir")
	})
	deny("Remove(/home/viewer/notes.txt)", func() error { return raw.Remove("/home/viewer/notes.txt") })
	deny("RemoveDirectory(/docs/sub)", func() error { return raw.RemoveDirectory("/docs/sub") })
	deny("Rename(notes.txt -> should-not-exist-rename.txt)", func() error {
		return raw.Rename("/home/viewer/notes.txt", "/home/viewer/should-not-exist-rename.txt")
	})
	deny("PosixRename(notes.txt -> should-not-exist-posix.txt)", func() error {
		return raw.PosixRename("/home/viewer/notes.txt", "/home/viewer/should-not-exist-posix.txt")
	})
	deny("Truncate(notes.txt, 0)", func() error { return raw.Truncate("/home/viewer/notes.txt", 0) })
	deny("Chmod(notes.txt, 0777)", func() error { return raw.Chmod("/home/viewer/notes.txt", 0o777) })
	deny("Chtimes(notes.txt)", func() error {
		return raw.Chtimes("/home/viewer/notes.txt", time.Now(), time.Now())
	})
	deny("Symlink(notes.txt -> should-not-exist-link)", func() error {
		return raw.Symlink("/home/viewer/notes.txt", "/home/viewer/should-not-exist-link")
	})
	deny("Hardlink(notes.txt -> should-not-exist-hardlink)", func() error {
		return raw.Link("/home/viewer/notes.txt", "/home/viewer/should-not-exist-hardlink")
	})

	// Read-only open through the raw client should still work after all the
	// rejected mutations.
	rf, roErr := raw.Open("/home/viewer/notes.txt")
	if roErr == nil {
		_, _ = io.Copy(io.Discard, rf)
		_ = rf.Close()
	}
	c.check(roErr == nil, "raw read-only Open(notes.txt) still works", fmt.Sprintf("error=%v", roErr))
	_ = raw.Close()

	// Non-session channels and non-SFTP session requests must be rejected.
	_, _, chanErr := sshClient.OpenChannel("direct-tcpip", nil)
	c.check(chanErr != nil, "non-session channel type rejected (direct-tcpip)", fmt.Sprintf("error=%v", chanErr))

	execSess, err := sshClient.NewSession()
	if c.check(err == nil, "open session channel for exec rejection test", fmt.Sprintf("%v", err)) {
		execErr := execSess.Run("id")
		c.check(execErr != nil, "exec request rejected", fmt.Sprintf("error=%v", execErr))
		_ = execSess.Close()
	}
	shellSess, err := sshClient.NewSession()
	if c.check(err == nil, "open session channel for shell rejection test", fmt.Sprintf("%v", err)) {
		shellErr := shellSess.Shell()
		c.check(shellErr != nil, "shell request rejected", fmt.Sprintf("error=%v", shellErr))
		_ = shellSess.Close()
	}
	subSess, err := sshClient.NewSession()
	if c.check(err == nil, "open session channel for non-sftp subsystem test", fmt.Sprintf("%v", err)) {
		subErr := subSess.RequestSubsystem("shell")
		c.check(subErr != nil, "subsystem other than sftp rejected", fmt.Sprintf("error=%v", subErr))
		_ = subSess.Close()
	}

	after, err := snapshotTree(root)
	if c.check(err == nil, "snapshot fixture tree after write-denial tests", fmt.Sprintf("%v", err)) {
		c.check(reflect.DeepEqual(before, after), "fixture files, metadata and directory tree unchanged after rejected writes/exec", "snapshot differs")
	}
}

func main() {
	defaultRoot := filepath.Join(tempBase(), "lfl-e2e", "root")
	addrFlag := flag.String("addr", "127.0.0.1:18022", "testsftp address")
	userFlag := flag.String("user", "viewer", "username")
	passwordFlag := flag.String("password", "viewer-pass", "password")
	rootFlag := flag.String("root", defaultRoot, "physical fixture root")
	knownHostsFlag := flag.String("known-hosts", filepath.Join(tempBase(), "lfl-e2e", "verify_known_hosts"), "known_hosts file used by this verification")
	modeFlag := flag.String("mode", "full", "full, mismatch, or trust")
	keyPathFlag := flag.String("key-path", "", "optional client private key; when set, also verifies sftpfs key authentication")
	keyPassphraseFlag := flag.String("key-passphrase", "", "optional passphrase for -key-path")
	mediaSourceFlag := flag.String("media-source", filepath.Join(tempBase(), "lfl-e2e", "media", "flower.mp4"), "original flower.mp4 used as byte-for-byte oracle")
	flag.Parse()

	c := &checker{}
	host, portText, err := net.SplitHostPort(*addrFlag)
	if err != nil {
		fmt.Printf("[FAIL] invalid -addr: %v\n", err)
		os.Exit(1)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		fmt.Printf("[FAIL] invalid -addr port: %v\n", err)
		os.Exit(1)
	}
	root, err := filepath.Abs(*rootFlag)
	if err != nil {
		fmt.Printf("[FAIL] root: %v\n", err)
		os.Exit(1)
	}
	knownHosts, err := filepath.Abs(*knownHostsFlag)
	if err != nil {
		fmt.Printf("[FAIL] known-hosts: %v\n", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Dir(knownHosts), 0o700); err != nil {
		fmt.Printf("[FAIL] mkdir known-hosts dir: %v\n", err)
		os.Exit(1)
	}
	cfg := sftpfs.Config{
		Host:           host,
		Port:           port,
		Username:       *userFlag,
		AuthMethod:     sftpfs.AuthPassword,
		Password:       *passwordFlag,
		KnownHostsPath: knownHosts,
		Timeout:        10 * time.Second,
	}

	if *modeFlag == "mismatch" {
		before, err := os.ReadFile(knownHosts)
		if err != nil {
			fmt.Printf("[FAIL] read existing known_hosts for mismatch mode: %v\n", err)
			os.Exit(1)
		}
		prompts := 0
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		client, err := sftpfs.Dial(ctx, cfg, func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
			prompts++
			return false, nil
		})
		cancel()
		if client != nil {
			_ = client.Close()
		}
		c.check(err != nil, "Dial with changed host key is rejected", fmt.Sprintf("err=%v", err))
		if err != nil {
			c.check(remote.KindOf(err) == remote.KindHostKeyMismatch, "changed host key classified as KindHostKeyMismatch", fmt.Sprintf("kind=%s err=%v", remote.KindOf(err), err))
		}
		c.check(prompts == 0, "host key mismatch never invokes trust prompt", fmt.Sprintf("prompts=%d", prompts))
		after, readErr := os.ReadFile(knownHosts)
		c.check(readErr == nil && bytes.Equal(before, after), "known_hosts unchanged after mismatch rejection", fmt.Sprintf("readErr=%v", readErr))
		fmt.Printf("\nSUMMARY mode=mismatch pass=%d fail=%d skip=%d\n", c.pass, c.fail, c.skipped)
		if c.fail > 0 {
			os.Exit(1)
		}
		fmt.Println("VERIFY OK (mismatch)")
		return
	}
	if *modeFlag == "trust" {
		if _, err := os.Stat(knownHosts); err != nil {
			fmt.Printf("[FAIL] stat existing known_hosts for trust mode: %v\n", err)
			os.Exit(1)
		}
		prompts := 0
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		client, err := sftpfs.Dial(ctx, cfg, func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
			prompts++
			return false, errors.New("unexpected prompt")
		})
		cancel()
		if client != nil {
			_ = client.Close()
		}
		c.check(err == nil, "Dial trusts persisted host key without prompting", fmt.Sprintf("err=%v", err))
		c.check(prompts == 0, "trust mode prompted 0 times", fmt.Sprintf("prompts=%d", prompts))
		fmt.Printf("\nSUMMARY mode=trust pass=%d fail=%d skip=%d\n", c.pass, c.fail, c.skipped)
		if c.fail > 0 {
			os.Exit(1)
		}
		fmt.Println("VERIFY OK (trust)")
		return
	}
	if *modeFlag != "full" {
		fmt.Printf("[FAIL] unknown -mode %q\n", *modeFlag)
		os.Exit(1)
	}

	_ = os.Remove(knownHosts)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	var promptInfos []sftpfs.HostKeyInfo
	client, err := sftpfs.Dial(ctx, cfg, func(_ context.Context, info sftpfs.HostKeyInfo) (bool, error) {
		promptInfos = append(promptInfos, info)
		return true, nil
	})
	if err != nil {
		fmt.Printf("[FAIL] sftpfs.Dial password auth: %v\n", err)
		os.Exit(1)
	}
	defer client.Close()
	c.ok("sftpfs.Dial password auth succeeded")
	if c.check(len(promptInfos) == 1, "first connection prompts once for unknown host key", fmt.Sprintf("prompts=%d", len(promptInfos))) {
		info := promptInfos[0]
		c.check(info.Address() == "[127.0.0.1]:"+strconv.Itoa(port) && info.Host == host && info.Port == port,
			"host key prompt address is [127.0.0.1]:"+strconv.Itoa(port), fmt.Sprintf("%+v", info))
		c.check(info.Algorithm == ssh.KeyAlgoED25519 && strings.HasPrefix(info.Fingerprint, "SHA256:"),
			"host key prompt algorithm/fingerprint populated ("+info.Algorithm+" "+info.Fingerprint+")", "")
		c.check(client.HostKeyWarning() == "", "host key persisted to known_hosts without warning", client.HostKeyWarning())
	}
	knownHostsAfterAccept, _ := os.ReadFile(knownHosts)
	c.check(len(knownHostsAfterAccept) > 0, "known_hosts contains accepted host key", fmt.Sprintf("bytes=%d", len(knownHostsAfterAccept)))

	promptCount2 := 0
	client2, err := sftpfs.Dial(ctx, cfg, func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
		promptCount2++
		return false, errors.New("unexpected prompt")
	})
	c.check(err == nil, "second Dial trusts persisted host key", fmt.Sprintf("err=%v", err))
	c.check(promptCount2 == 0, "second Dial does not prompt again", fmt.Sprintf("prompts=%d", promptCount2))
	if client2 != nil {
		_ = client2.Close()
	}

	// Wrong password on a known host must fail as KindAuth and never prompt.
	badCfg := cfg
	badCfg.Password = "wrong-password-for-negative-test"
	promptCountBad := 0
	badClient, badErr := sftpfs.Dial(ctx, badCfg, func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
		promptCountBad++
		return false, nil
	})
	if badClient != nil {
		_ = badClient.Close()
	}
	c.check(badErr != nil && remote.KindOf(badErr) == remote.KindAuth, "wrong password classified as KindAuth", fmt.Sprintf("err=%v", badErr))
	c.check(promptCountBad == 0, "wrong password on known host does not prompt", fmt.Sprintf("prompts=%d", promptCountBad))

	if *keyPathFlag != "" {
		keyCfg := cfg
		keyCfg.AuthMethod = sftpfs.AuthKey
		keyCfg.KeyPath = *keyPathFlag
		keyCfg.KeyPassphrase = *keyPassphraseFlag
		keyCfg.Password = ""
		keyPrompts := 0
		keyClient, keyErr := sftpfs.Dial(ctx, keyCfg, func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
			keyPrompts++
			return false, errors.New("unexpected prompt")
		})
		if c.check(keyErr == nil, "sftpfs.Dial public-key auth succeeded", fmt.Sprintf("err=%v", keyErr)) {
			fp, fpErr := keyClient.RealPath(ctx, ".")
			c.check(fpErr == nil && fp == "/home/viewer", "key-auth session RealPath(\".\") == /home/viewer", fmt.Sprintf("got %q err=%v", fp, fpErr))
			c.check(keyPrompts == 0, "key-auth session on known host does not prompt", fmt.Sprintf("prompts=%d", keyPrompts))
			_ = keyClient.Close()
		}
	} else {
		c.skip("sftpfs public-key auth", "-key-path not supplied")
	}

	// RealPath.
	if fp, err := client.RealPath(ctx, "."); c.check(err == nil && fp == "/home/viewer", "RealPath(\".\") == /home/viewer (virtual, no drive letter)", fmt.Sprintf("got %q err=%v", fp, err)) {
		c.check(!strings.ContainsAny(fp, "\\:"), "RealPath result contains no Windows separator/drive", fp)
	}
	if fp, err := client.RealPath(ctx, "/"); c.check(err == nil && fp == "/", "RealPath(\"/\") == /", fmt.Sprintf("got %q err=%v", fp, err)) {
		_ = fp
	}
	fpParent, parentErr := client.RealPath(ctx, "..")
	c.check(parentErr == nil && fpParent == "/home", "RealPath(\"..\") == /home", fmt.Sprintf("got %q err=%v", fpParent, parentErr))
	fpChinese, chineseErr := client.RealPath(ctx, "/home/viewer/中文 文件夹")
	c.check(chineseErr == nil && fpChinese == "/home/viewer/中文 文件夹", "RealPath keeps Chinese/space path virtual", fmt.Sprintf("got %q err=%v", fpChinese, chineseErr))
	_, missingErr := client.RealPath(ctx, "/home/viewer/does-not-exist")
	c.check(missingErr != nil && remote.KindOf(missingErr) == remote.KindNotExist, "RealPath(missing) classified KindNotExist", fmt.Sprintf("err=%v", missingErr))
	escaped, escapeErr := client.RealPath(ctx, "/../../../../Windows")
	c.check(escapeErr != nil, "RealPath(/../../../../Windows) cannot escape virtual root", fmt.Sprintf("got %q err=%v", escaped, escapeErr))
	_, backslashErr := client.RealPath(ctx, `\home\viewer`)
	c.check(backslashErr != nil, "RealPath with Windows backslashes rejected", fmt.Sprintf("err=%v", backslashErr))

	// Directory listings against the physical fixture tree.
	rootEntries, _ := checkDir(c, ctx, client, root, "/")
	homeEntries, _ := checkDir(c, ctx, client, root, "/home/viewer")
	checkDir(c, ctx, client, root, "/home/viewer/中文 文件夹")
	checkDir(c, ctx, client, root, "/home/viewer/media")
	checkDir(c, ctx, client, root, "/docs")
	checkDir(c, ctx, client, root, "/docs/sub")
	checkDir(c, ctx, client, root, "/var/log")
	_, _ = rootEntries, homeEntries
	_, hidden1 := findEntry(homeEntries, ".hidden.txt")
	_, hidden2 := findEntry(homeEntries, ".bashrc")
	c.check(hidden1 && hidden2, "SFTP List includes dotfiles .hidden.txt and .bashrc (UI filtering is separate)", "")
	if e, ok := findEntry(homeEntries, "big.log"); c.check(ok && e.Size > 300*1024, "big.log > 300 KiB", fmt.Sprintf("entry=%+v", e)) {
		_ = e
	}
	_, listMissingErr := client.List(ctx, "/home/viewer/no-such-dir")
	c.check(listMissingErr != nil && remote.KindOf(listMissingErr) == remote.KindNotExist, "List(missing) classified KindNotExist", fmt.Sprintf("err=%v", listMissingErr))
	_, listFileErr := client.List(ctx, "/home/viewer/notes.txt")
	c.check(listFileErr != nil, "List(regular file) returns error", fmt.Sprintf("err=%v", listFileErr))

	// Stat follows symlinks and matches local metadata for regular files/dirs.
	for _, remotePath := range []string{"/", "/home/viewer", "/home/viewer/欢迎 日志.log", "/home/viewer/media/flower.mp4", "/docs/sub", "/var/log/app.log"} {
		li, statErr := os.Stat(localPath(root, remotePath))
		if statErr != nil {
			c.check(false, "local stat oracle "+remotePath, statErr.Error())
			continue
		}
		re, err := client.Stat(ctx, remotePath)
		c.check(err == nil && re.IsDir == li.IsDir() && re.Size == li.Size() && !re.IsSymlink,
			"Stat "+remotePath+" matches local dir/size and is not symlink",
			fmt.Sprintf("err=%v got=%+v local isDir=%v size=%d", err, re, li.IsDir(), li.Size()))
	}
	_, statMissingErr := client.Stat(ctx, "/home/viewer/no-such-file")
	c.check(statMissingErr != nil && remote.KindOf(statMissingErr) == remote.KindNotExist, "Stat(missing) classified KindNotExist", fmt.Sprintf("err=%v", statMissingErr))

	// Symlink semantics: only exercised when the OS allowed symlink creation.
	linkDirLocal := filepath.Join(root, "home", "viewer", "link-to-docs")
	linkFileLocal := filepath.Join(root, "home", "viewer", "link-to-notes.txt")
	brokenLocal := filepath.Join(root, "home", "viewer", "broken-link")
	if li, err := os.Lstat(linkDirLocal); err == nil && li.Mode()&os.ModeSymlink != 0 {
		entries, _ := client.List(ctx, "/home/viewer")
		e, ok := findEntry(entries, "link-to-docs")
		c.check(ok && e.IsSymlink && e.Type == "symlink", "List reports link-to-docs as symlink", fmt.Sprintf("%+v", e))
		fp, err := client.RealPath(ctx, "/home/viewer/link-to-docs")
		c.check(err == nil && fp == "/docs", "RealPath(link-to-docs) == /docs", fmt.Sprintf("got %q err=%v", fp, err))
		st, err := client.Stat(ctx, "/home/viewer/link-to-docs")
		c.check(err == nil && st.IsDir && !st.IsSymlink && st.Type == "dir", "Stat(link-to-docs) follows to directory", fmt.Sprintf("%+v err=%v", st, err))
		checkDir(c, ctx, client, root, "/home/viewer/link-to-docs")
	} else {
		c.skip("directory symlink link-to-docs", "OS symlink not created (Windows privilege)")
	}
	if li, err := os.Lstat(linkFileLocal); err == nil && li.Mode()&os.ModeSymlink != 0 {
		entries, _ := client.List(ctx, "/home/viewer")
		e, ok := findEntry(entries, "link-to-notes.txt")
		c.check(ok && e.IsSymlink && e.Type == "symlink", "List reports link-to-notes.txt as symlink", fmt.Sprintf("%+v", e))
		fp, err := client.RealPath(ctx, "/home/viewer/link-to-notes.txt")
		c.check(err == nil && fp == "/home/viewer/notes.txt", "RealPath(link-to-notes.txt) == /home/viewer/notes.txt", fmt.Sprintf("got %q err=%v", fp, err))
		data, err := readAll(ctx, client, "/home/viewer/link-to-notes.txt")
		local, _ := os.ReadFile(localPath(root, "/home/viewer/notes.txt"))
		c.check(err == nil && bytes.Equal(data, local), "Open/ReadAt through file symlink returns notes.txt", fmt.Sprintf("err=%v len=%d", err, len(data)))
	} else {
		c.skip("file symlink link-to-notes.txt", "OS symlink not created (Windows privilege)")
	}
	if li, err := os.Lstat(brokenLocal); err == nil && li.Mode()&os.ModeSymlink != 0 {
		entries, _ := client.List(ctx, "/home/viewer")
		e, ok := findEntry(entries, "broken-link")
		c.check(ok && e.IsSymlink && e.Type == "symlink", "List reports broken-link as symlink", fmt.Sprintf("%+v", e))
		_, err := client.Stat(ctx, "/home/viewer/broken-link")
		c.check(err != nil && remote.KindOf(err) == remote.KindNotExist, "Stat(broken-link) classified KindNotExist", fmt.Sprintf("err=%v", err))
	} else {
		c.skip("broken symlink broken-link", "OS symlink not created (Windows privilege)")
	}

	// Full-file reads through sftpfs Reader.ReadAt, compared to local bytes.
	allFiles := []string{
		"home/viewer/欢迎 日志.log",
		"home/viewer/notes.txt",
		"home/viewer/big.log",
		"home/viewer/empty.txt",
		"home/viewer/binary.dat",
		"home/viewer/data.bin",
		"home/viewer/photo.png",
		"home/viewer/broken.jpg",
		"home/viewer/.hidden.txt",
		"home/viewer/.bashrc",
		"home/viewer/archive.zip",
		"home/viewer/中文 文件夹/说明.txt",
		"docs/README.txt",
		"docs/sub/note.txt",
		"var/log/app.log",
	}
	readData := make(map[string][]byte)
	for _, rel := range allFiles {
		remotePath := "/" + rel
		localBytes, err := os.ReadFile(localPath(root, remotePath))
		if err != nil {
			c.check(false, "local oracle "+rel, err.Error())
			continue
		}
		got, err := readAll(ctx, client, remotePath)
		if c.check(err == nil && bytes.Equal(got, localBytes),
			fmt.Sprintf("Open + ReadAt full content %s (%d bytes)", remotePath, len(localBytes)),
			fmt.Sprintf("err=%v got=%d want=%d equal=%v", err, len(got), len(localBytes), bytes.Equal(got, localBytes))) {
			readData[rel] = got
		}
	}
	if data, ok := readData["home/viewer/欢迎 日志.log"]; ok {
		c.check(utf8.Valid(data) && bytes.Contains(data, []byte("欢迎使用 Linux File Look")) && bytes.Count(data, []byte("\n")) >= 20,
			"欢迎 日志.log is valid UTF-8 multiline Chinese log", "")
	}
	if data, ok := readData["home/viewer/notes.txt"]; ok {
		maxLine := 0
		for _, line := range strings.Split(string(data), "\n") {
			if n := utf8.RuneCountInString(line); n > maxLine {
				maxLine = n
			}
		}
		c.check(maxLine >= 150, fmt.Sprintf("notes.txt has a long line >=150 columns (max=%d)", maxLine), "")
	}
	if data, ok := readData["home/viewer/big.log"]; ok {
		c.check(len(data) > 300*1024, fmt.Sprintf("big.log > 300 KiB through ReadAt (%d bytes)", len(data)), "")
	}
	if data, ok := readData["home/viewer/empty.txt"]; ok {
		c.check(len(data) == 0, "empty.txt returns zero bytes and clean EOF", "")
	}
	if data, ok := readData["home/viewer/binary.dat"]; ok {
		c.check(bytes.IndexByte(data, 0) >= 0, "binary.dat contains NUL bytes", "")
	}
	if data, ok := readData["home/viewer/photo.png"]; ok {
		img, err := png.Decode(bytes.NewReader(data))
		c.check(err == nil && img.Bounds().Dx() == 64 && img.Bounds().Dy() == 48,
			"photo.png decodes as valid 64x48 PNG", fmt.Sprintf("err=%v", err))
	}
	if data, ok := readData["home/viewer/broken.jpg"]; ok {
		c.check(len(data) >= 2 && data[0] == 0xFF && data[1] == 0xD8, "broken.jpg starts with JPEG SOI but is intentionally corrupt", "")
	}
	if data, ok := readData["home/viewer/archive.zip"]; ok {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if c.check(err == nil, "archive.zip is a valid non-empty ZIP", fmt.Sprintf("err=%v", err)) {
			c.check(len(zr.File) == 1 && zr.File[0].Name == "readme.txt", "archive.zip contains readme.txt", fmt.Sprintf("files=%d", len(zr.File)))
		}
	}

	// Random ReadAt checks including short reads and EOF behavior.
	if notesLocal, err := os.ReadFile(localPath(root, "/home/viewer/notes.txt")); err == nil {
		checkRandomRead(c, ctx, client, "/home/viewer/notes.txt", notesLocal)
	}
	if bigLocal, err := os.ReadFile(localPath(root, "/home/viewer/big.log")); err == nil {
		r, openErr := client.Open(ctx, "/home/viewer/big.log")
		if c.check(openErr == nil, "Open big.log for mid-file random ReadAt", fmt.Sprintf("err=%v", openErr)) {
			buf := make([]byte, 4096)
			const off = 350000
			n, err := r.ReadAt(buf, off)
			c.check(err == nil && n == len(buf) && bytes.Equal(buf, bigLocal[off:off+len(buf)]),
				"ReadAt big.log offset=350000 len=4096 matches local bytes", fmt.Sprintf("n=%d err=%v", n, err))
			_ = r.Close()
		}
	}

	// Media: read the entire copied flower.mp4 through SFTP and compare with
	// the original source file and the local fixture copy.
	mediaRemote := "/home/viewer/media/flower.mp4"
	if _, err := os.Stat(*mediaSourceFlag); err == nil {
		srcHash, srcSize, err := fileSHA256(*mediaSourceFlag)
		if c.check(err == nil, "hash original flower.mp4 source", fmt.Sprintf("%v", err)) {
			got, err := readAll(ctx, client, mediaRemote)
			c.check(err == nil && int64(len(got)) == srcSize && sha256Hex(got) == srcHash,
				fmt.Sprintf("ReadAt %s full %d bytes matches original flower.mp4 sha256=%s", mediaRemote, srcSize, srcHash),
				fmt.Sprintf("err=%v len=%d sha256=%s", err, len(got), sha256Hex(got)))
			mp4SigOK := len(got) > 12 && string(got[4:8]) == "ftyp"
			c.check(mp4SigOK, "flower.mp4 has MP4 ftyp signature", "")
			againHash, againSize, againErr := fileSHA256(*mediaSourceFlag)
			c.check(againErr == nil && againHash == srcHash && againSize == srcSize, "original source flower.mp4 unchanged after verification reads", "")
		}
	} else {
		c.skip("flower.mp4 ReadAt/hash", "source media/flower.mp4 not found")
	}

	// Opening a directory/missing file is rejected gracefully.
	_, openDirErr := client.Open(ctx, "/home/viewer")
	c.check(openDirErr != nil, "Open(directory) rejected", fmt.Sprintf("err=%v", openDirErr))
	_, openMissingErr := client.Open(ctx, "/home/viewer/no-such-file")
	c.check(openMissingErr != nil && remote.KindOf(openMissingErr) == remote.KindNotExist, "Open(missing) classified KindNotExist", fmt.Sprintf("err=%v", openMissingErr))

	// Raw client checks: write operations must be denied and never mutate files.
	rawWriteChecks(c, *addrFlag, *userFlag, *passwordFlag, root)

	// The high-level client must still be usable after all rejected operations.
	stillEntries, stillErr := client.List(ctx, "/")
	c.check(stillErr == nil && len(stillEntries) >= 3, "sftpfs.Client still lists / after rejected writes/exec", fmt.Sprintf("err=%v entries=%d", stillErr, len(stillEntries)))

	fmt.Printf("\nSUMMARY mode=full pass=%d fail=%d skip=%d\n", c.pass, c.fail, c.skipped)
	if c.fail > 0 {
		fmt.Println("VERIFY FAILED")
		os.Exit(1)
	}
	fmt.Println("VERIFY OK")
}
