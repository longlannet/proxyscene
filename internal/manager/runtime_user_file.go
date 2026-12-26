package manager

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// At most one replacement is in flight under the host lock. Bind both inodes
// to that step before claiming the original name. No unrelated file contents
// or credentials are copied into the transition record.
type runtimeUserFileClaim struct {
	Scene    Scene                `json:"scene"`
	User     string               `json:"user"`
	Relative string               `json:"relative"`
	Temp     string               `json:"temp"`
	Before   runtimeUserFileState `json:"before"`
	After    runtimeUserFileState `json:"after"`
}

type runtimeUserFileState struct {
	Metadata userFileMetadata `json:"metadata"`
	Digest   string           `json:"digest"`
}

type runtimeUserFiles struct {
	resources  *runtimeResourceSnapshot
	checkpoint func() error
}

func (c *runtimeUserFileClaim) identity(s *runtimeResourceSnapshot) *persistedUserIdentity {
	switch c.Scene {
	case SceneDev:
		if s.Dev == nil {
			return nil
		}
		for _, item := range s.Dev.Users {
			v := item.Values
			if v == nil || v.User != c.User {
				continue
			}
			if v.NPMManaged && c.Relative == ".npmrc" {
				return v.Identity
			}
			if v.GitManaged {
				path, err := devGitConfigPath(v.Identity, v.GitConfigLocation)
				if err == nil && path == filepath.Join(v.Identity.Home, c.Relative) {
					return v.Identity
				}
			}
		}
	case SceneTelegram:
		if s.Telegram != nil && c.Relative == ".openclaw/openclaw.json" {
			for _, item := range s.Telegram.OpenClaw {
				if item.User == c.User {
					return item.Identity
				}
			}
		}
	}
	return nil
}

func (s *runtimeResourceSnapshot) validateUserFileClaim() error {
	c := s.PendingUserFile
	if c == nil {
		return nil
	}
	id := c.identity(s)
	if id == nil || filepath.Clean(c.Relative) != c.Relative || !filepath.IsLocal(c.Relative) ||
		filepath.Base(c.Temp) != c.Temp || !strings.HasPrefix(c.Temp, "."+filepath.Base(c.Relative)+".tmp.") || strings.IndexByte(c.Temp, 0) >= 0 {
		return errors.New("用户配置隔离记录超出已绑定的文件范围")
	}
	for _, f := range []runtimeUserFileState{c.Before, c.After} {
		digest, err := hex.DecodeString(f.Digest)
		m := f.Metadata
		if err != nil || len(digest) != 32 || m.UID != id.UID || m.GID < 0 || m.Mode != m.Mode.Perm() || m.Inode == 0 {
			return errors.New("用户配置隔离记录的身份、权限或摘要无效")
		}
	}
	if c.Before.Metadata.Device != c.After.Metadata.Device || c.Before.Metadata.Inode == c.After.Metadata.Inode ||
		c.Before.Metadata.Mode != c.After.Metadata.Mode || c.Before.Metadata.GID != c.After.Metadata.GID {
		return errors.New("用户配置隔离记录的替换文件无效")
	}
	return nil
}

func runtimeUserFileAt(dirFD int, name string, uid int) (*runtimeUserFileState, error) {
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	meta, err := readUserFileMetadata(fd)
	if err != nil {
		return nil, err
	}
	if meta.UID != uid {
		return nil, errUserFileChanged
	}
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(file, maxDevConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if size > maxDevConfigBytes {
		return nil, errUserFileChanged
	}
	if err := meta.verifyFD(fd, true); err != nil {
		return nil, err
	}
	return &runtimeUserFileState{*meta, hex.EncodeToString(hash.Sum(nil))}, nil
}

var userFileCASAfterPublish = func(string) {}

// The candidate is synced first so the receipt can identify its exact inode.
// A failed claim cannot authorize removal of a later administrator's file.
func (tx *runtimeUserFiles) replace(scene Scene, user string, identity localUserIdentity, path string, before, after []byte, metadata *userFileMetadata) error {
	if tx.resources.PendingUserFile != nil {
		return errors.New("上一用户配置隔离尚未恢复")
	}
	clean, dirFD, err := openUserFileDirForIdentity(user, identity, path, false)
	if err != nil {
		return err
	}
	defer unix.Close(dirFD)
	if err := ensureDevConfigNoQuarantine(dirFD); err != nil {
		return err
	}
	rel, err := filepath.Rel(identity.Home, clean)
	if err != nil {
		return err
	}
	base := filepath.Base(clean)
	original, err := runtimeUserFileAt(dirFD, base, identity.UID)
	if err != nil {
		return err
	}
	if original == nil || original.Digest != contentDigest(before) || metadata != nil && original.Metadata != *metadata {
		return errUserFileChanged
	}
	m := original.Metadata
	check := func() error {
		current, err := runtimeUserFileAt(dirFD, base, identity.UID)
		if err != nil {
			return err
		}
		if current == nil || *current != *original {
			return errUserFileChanged
		}
		return nil
	}
	claim := func(tmp string) error {
		next, err := runtimeUserFileAt(dirFD, tmp, identity.UID)
		if err != nil {
			return err
		}
		if next == nil || next.Digest != contentDigest(after) {
			return errUserFileChanged
		}
		c := &runtimeUserFileClaim{Scene: scene, User: user, Relative: rel, Temp: tmp, Before: *original, After: *next}
		bound := c.identity(tx.resources)
		if bound == nil || bound.Home != identity.Home || bound.UID != identity.UID || bound.GID != identity.GID {
			return errUserFileChanged
		}
		tx.resources.PendingUserFile = c
		if err := tx.checkpoint(); err != nil {
			tx.resources.PendingUserFile = nil
			return err
		}
		// Persisting a large receipt can take time. Recheck the source
		// immediately before the rename as well as after claiming it.
		if err := check(); err != nil {
			tx.resources.PendingUserFile = nil
			if scene == SceneDev {
				return errors.Join(errDevPlanChanged, err)
			}
			return err
		}
		if err := unix.Renameat2(dirFD, base, dirFD, userFileQuarantineName, unix.RENAME_NOREPLACE); err != nil {
			tx.resources.PendingUserFile = nil
			return err
		}
		userFileCASAfterQuarantine(clean)
		retained, err := runtimeUserFileAt(dirFD, userFileQuarantineName, identity.UID)
		if err != nil {
			return err
		}
		if retained == nil || *retained != *original {
			return errUserFileChanged
		}
		return nil
	}
	if err := publishUserFileAt(dirFD, base, after, m.Mode, m.UID, m.GID, true, check, claim); err != nil {
		return err
	}
	userFileCASAfterPublish(clean)
	// Git already holds the ordinary .lock across this call.
	return tx.settleFile(identity)
}

// Settle before looking at per-key proxy values. A missing file cannot mean
// "no proxy" while a claim is outstanding. The receipt stays live on conflict.
func (tx *runtimeUserFiles) settle(scene Scene) error {
	if tx == nil || tx.resources.PendingUserFile == nil {
		return nil
	}
	c := tx.resources.PendingUserFile
	if c.Scene != scene {
		return errors.New("用户配置隔离记录与待恢复场景不符")
	}
	if err := tx.resources.validateUserFileClaim(); err != nil {
		return err
	}
	id := c.identity(tx.resources)
	lookup := devLookupUserIdentity
	if scene == SceneTelegram {
		lookup = openClawLookupUserIdentity
	}
	identity, err := verifyPersistedUserIdentity(c.User, id, lookup)
	if err != nil {
		return err
	}
	if c.Scene == SceneDev && c.Relative != ".npmrc" {
		// A crash can leave our marker lock even when no proxy keys need
		// changing. Reacquire it, preserving ordinary Git writers' locks.
		return withDevGitLock(c.User, id, filepath.Join(id.Home, c.Relative), func() error {
			return tx.settleFile(identity)
		})
	}
	return tx.settleFile(identity)
}

func (tx *runtimeUserFiles) settleFile(identity localUserIdentity) error {
	c := tx.resources.PendingUserFile
	path, dirFD, err := openUserFileDirForIdentity(c.User, identity, filepath.Join(identity.Home, c.Relative), false)
	if err != nil {
		return err
	}
	defer unix.Close(dirFD)
	final, err := runtimeUserFileAt(dirFD, filepath.Base(path), identity.UID)
	if err != nil {
		return err
	}
	retained, err := runtimeUserFileAt(dirFD, userFileQuarantineName, identity.UID)
	if err != nil {
		return err
	}
	conflict := fmt.Errorf("用户配置 %s 或隔离文件与事务记录不符，已保留现场：%w", path, errUserFileChanged)
	staged, err := runtimeUserFileAt(dirFD, c.Temp, identity.UID)
	if err != nil {
		return err
	}
	if staged != nil && *staged != c.After {
		return conflict
	}
	switch {
	case retained == nil:
		if final == nil || (*final != c.Before && *final != c.After) {
			return conflict
		}
	case *retained != c.Before:
		return conflict
	case final == nil:
		if err := restoreUserFileQuarantine(dirFD, path); err != nil {
			return err
		}
	case *final == c.After:
		if err := removeUserFileQuarantine(dirFD, filepath.Join(filepath.Dir(path), userFileQuarantineName)); err != nil {
			return err
		}
	default:
		return conflict
	}
	// A real process crash can also strand the staged candidate. Only the
	// exact inode identified by this transaction may be discarded.
	if staged != nil {
		if err := unix.Unlinkat(dirFD, c.Temp, 0); err != nil {
			return err
		}
	}
	if err := unix.Fsync(dirFD); err != nil {
		return err
	}
	tx.resources.PendingUserFile = nil
	return nil
}
