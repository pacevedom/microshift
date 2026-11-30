package certificates

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/opencontainers/selinux/go-selinux"
	"github.com/openshift/microshift/pkg/util/cryptomaterial"
	"golang.org/x/sys/unix"
)

const (
	apiFileJournal   = ".api-server-credentials"
	apiFileManifest  = "manifest"
	apiFilePending   = "activating"
	apiFileRestore   = "restoring"
	apiFileDirectory = unix.O_RDONLY | unix.O_DIRECTORY
)

type apiFileChange struct {
	Path           string
	HadOriginal    bool
	Remove         bool
	MissingParents int
}

// APIFileTransaction replaces only the API server's external serving pair and
// host-specific admin kubeconfigs. Callers hold the certificate operation lock
// from preparation through finalization or rollback.
type APIFileTransaction struct {
	dataDir   string
	changes   []apiFileChange
	started   bool
	activated bool
	closed    bool
}

// PrepareAPIFileTransaction stages both generations without modifying any active
// file or directory. Paths are relative to dataDir; nil content means delete.
func PrepareAPIFileTransaction(dataDir string, files map[string][]byte) (*APIFileTransaction, error) {
	data, err := openAPIDataDir(dataDir)
	if err != nil {
		return nil, err
	}
	defer data.Close()
	if err := discardAPIStaging(data); err != nil {
		return nil, err
	}

	paths := make([]string, 0, len(files))
	for path := range files {
		if err := validateAPIFilePath(path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	slices.Sort(paths)

	tx := &APIFileTransaction{dataDir: dataDir}
	var journal *os.File
	staged := false
	defer func() {
		if journal != nil {
			if !staged {
				_ = discardAPIJournal(data, journal)
			}
			_ = journal.Close()
		}
	}()
	for _, path := range paths {
		change, err := stageAPIFile(data, &journal, path, files[path], len(tx.changes))
		if err != nil {
			return nil, fmt.Errorf("stage API credential %q: %w", path, err)
		}
		if change != nil {
			tx.changes = append(tx.changes, *change)
		}
	}
	if journal != nil {
		manifest, err := json.Marshal(tx.changes)
		if err != nil {
			return nil, err
		}
		if err := writeAPIFile(journal, apiFileManifest, bytes.NewReader(manifest), nil, false); err != nil {
			return nil, err
		}
		if err := journal.Sync(); err != nil {
			return nil, err
		}
		if err := data.Sync(); err != nil {
			return nil, err
		}
	}
	staged = true
	return tx, nil
}

func stageAPIFile(data *os.File, journal **os.File, path string, candidate []byte, index int) (*apiFileChange, error) {
	parent, missing, err := openAPIParent(data, filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	change := &apiFileChange{Path: path, Remove: candidate == nil, MissingParents: missing}
	var original *os.File
	var old []byte
	if missing == 0 {
		original, err = openAPIRegular(parent, filepath.Base(path))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if original != nil {
			defer original.Close()
			change.HadOriginal = true
			old, err = io.ReadAll(original)
			if err != nil {
				return nil, err
			}
		}
	}
	if (!change.HadOriginal && change.Remove) || (change.HadOriginal && !change.Remove && bytes.Equal(old, candidate)) {
		return nil, nil
	}
	if *journal == nil {
		if err := unix.Mkdirat(apiFD(data), apiFileJournal, 0700); err != nil {
			return nil, err
		}
		*journal, err = openAPIJournal(data)
		if err != nil {
			return nil, err
		}
		if err := matchAPIFileLabel(*journal, data); err != nil {
			return nil, err
		}
	}
	if original != nil {
		if err := writeAPIFile(*journal, apiOriginalName(index), bytes.NewReader(old), original, true); err != nil {
			return nil, err
		}
	}
	if !change.Remove {
		label := parent
		if original != nil {
			label = original
		}
		if err := writeAPIFile(*journal, apiCandidateName(index), bytes.NewReader(candidate), label, false); err != nil {
			return nil, err
		}
	}
	return change, nil
}

// Activate records the rollback decision durably, then serially installs the
// scoped changes. Call only after the API server has stopped. On any error the
// caller must roll back before restarting the old API server.
func (tx *APIFileTransaction) Activate() error {
	if tx.closed || tx.started || tx.activated {
		return fmt.Errorf("API credential transaction cannot be activated again")
	}
	if len(tx.changes) != 0 {
		err := tx.withJournal(func(data, journal *os.File) error {
			if err := markAPIActivation(journal); err != nil {
				return err
			}
			tx.started = true
			for i, change := range tx.changes {
				if err := applyAPIFile(data, journal, i, change); err != nil {
					return fmt.Errorf("activate API credential %q: %w", change.Path, err)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	tx.activated = true
	return nil
}

func applyAPIFile(data, journal *os.File, index int, change apiFileChange) error {
	parentPath := filepath.Dir(change.Path)
	parent, missing, err := openAPIParent(data, parentPath)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	if missing > change.MissingParents {
		return fmt.Errorf("an existing parent directory disappeared")
	}
	parts := strings.Split(parentPath, string(filepath.Separator))
	for _, component := range parts[len(parts)-missing:] {
		if err := unix.Mkdirat(apiFD(parent), component, 0700); err != nil {
			return err
		}
		if err := parent.Sync(); err != nil {
			return err
		}
		next, err := openAPIAt(parent, component, apiFileDirectory, 0)
		if err != nil {
			return err
		}
		_ = parent.Close()
		parent = next
	}
	name := filepath.Base(change.Path)
	if err := checkAPIRegular(parent, name); err != nil {
		return err
	}
	if change.Remove {
		if err := unlinkAPIFile(parent, name); err != nil {
			return err
		}
		return parent.Sync()
	}
	return installAPIFile(journal, apiCandidateName(index), parent, name)
}

// Finalize commits an activated generation after the new API server is ready.
// On error the transaction can still be rolled back. After the marker removal
// is durable, journal cleanup is best-effort and cannot cause a failed commit.
func (tx *APIFileTransaction) Finalize() error {
	if !tx.activated || tx.closed {
		return fmt.Errorf("API credential transaction is not active")
	}
	if tx.started {
		if err := tx.withJournal(finishAPIActivation); err != nil {
			return err
		}
	}
	tx.closed = true
	return nil
}

// Rollback discards unused staging or restores the scoped originals. An error
// after activation begins requires recovery before running the old API server.
func (tx *APIFileTransaction) Rollback() error {
	if tx.closed {
		return nil
	}
	if len(tx.changes) == 0 {
		tx.closed = true
		return nil
	}
	err := tx.withJournal(func(data, journal *os.File) error {
		if !tx.started {
			return discardAPIJournal(data, journal)
		}
		// A failed Finalize may have unlinked the marker without syncing it.
		if err := markAPIActivation(journal); err != nil {
			return err
		}
		return rollbackAPIActivation(data, journal, tx.changes)
	})
	if err != nil {
		if tx.started {
			return &RecoveryError{err}
		}
		return err
	}
	tx.closed = true
	return nil
}

// PendingAPIFileTransaction reports whether active credentials may need
// recovery. It does not discard staging or change active files.
func PendingAPIFileTransaction(dataDir string) (bool, error) {
	data, err := openAPIDataDir(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer data.Close()
	journal, err := openAPIJournal(data)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer journal.Close()
	return hasAPIActivation(journal)
}

// RecoverAPIFileTransaction restores interrupted activations before startup.
// Unused staging and committed journals have no marker and need only cleanup.
func RecoverAPIFileTransaction(dataDir string) error {
	data, err := openAPIDataDir(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer data.Close()
	journal, err := openAPIJournal(data)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer journal.Close()
	pending, err := hasAPIActivation(journal)
	if err != nil {
		return err
	}
	if !pending {
		return discardAPIJournal(data, journal)
	}
	changes, err := readAPIManifest(journal)
	if err == nil {
		err = rollbackAPIActivation(data, journal, changes)
	}
	if err != nil {
		return &RecoveryError{err}
	}
	return nil
}

func (tx *APIFileTransaction) withJournal(run func(data, journal *os.File) error) error {
	data, err := openAPIDataDir(tx.dataDir)
	if err != nil {
		return err
	}
	defer data.Close()
	journal, err := openAPIJournal(data)
	if err != nil {
		return err
	}
	defer journal.Close()
	return run(data, journal)
}

func readAPIManifest(journal *os.File) ([]apiFileChange, error) {
	file, err := openAPIRegular(journal, apiFileManifest)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	manifest, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	var changes []apiFileChange
	if err := json.Unmarshal(manifest, &changes); err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		return nil, fmt.Errorf("empty API credential activation journal")
	}
	for i, change := range changes {
		if err := validateAPIFilePath(change.Path); err != nil {
			return nil, err
		}
		if (i > 0 && changes[i-1].Path >= change.Path) ||
			(change.Remove && !change.HadOriginal) ||
			(change.HadOriginal && change.MissingParents != 0) ||
			change.MissingParents < 0 || change.MissingParents > strings.Count(change.Path, string(filepath.Separator)) {
			return nil, fmt.Errorf("invalid API credential journal entry for %q", change.Path)
		}
	}
	return changes, nil
}

func rollbackAPIActivation(data, journal *os.File, changes []apiFileChange) error {
	for i := len(changes) - 1; i >= 0; i-- {
		if err := restoreAPIFile(data, journal, i, changes[i]); err != nil {
			return fmt.Errorf("restore API credential %q: %w", changes[i].Path, err)
		}
	}
	return finishAPIActivation(data, journal)
}

func restoreAPIFile(data, journal *os.File, index int, change apiFileChange) error {
	dir := filepath.Dir(change.Path)
	parent, missing, err := openAPIParent(data, dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	name := filepath.Base(change.Path)
	if missing == 0 {
		if err := checkAPIRegular(parent, name); err != nil {
			return err
		}
	}
	if change.HadOriginal {
		if missing != 0 {
			return fmt.Errorf("original credential directory disappeared")
		}
		original, err := openAPIRegular(journal, apiOriginalName(index))
		if err != nil {
			return err
		}
		defer original.Close()
		// Keep the durable original until the marker is gone so interruption
		// during a restore cannot consume the only rollback copy.
		if err := unlinkAPIFile(journal, apiFileRestore); err != nil {
			return err
		}
		if err := writeAPIFile(journal, apiFileRestore, original, original, true); err != nil {
			return err
		}
		return installAPIFile(journal, apiFileRestore, parent, name)
	}
	if missing == 0 {
		if err := unlinkAPIFile(parent, name); err != nil {
			return err
		}
		if err := parent.Sync(); err != nil {
			return err
		}
	}
	for range change.MissingParents {
		if err := removeAPIEmptyDir(data, dir); err != nil {
			return err
		}
		dir = filepath.Dir(dir)
	}
	return nil
}

func removeAPIEmptyDir(data *os.File, path string) error {
	parent, missing, err := openAPIParent(data, filepath.Dir(path))
	if err != nil {
		return err
	}
	defer parent.Close()
	if missing != 0 {
		return nil
	}
	if err := unix.Unlinkat(apiFD(parent), filepath.Base(path), unix.AT_REMOVEDIR); err != nil &&
		!errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ENOTEMPTY) {
		return err
	}
	// Even if already absent, sync the deletion in case earlier recovery
	// was interrupted after rmdir but before the parent directory was synced.
	return parent.Sync()
}

func validateAPIFilePath(path string) error {
	if filepath.IsLocal(path) && filepath.Clean(path) == path && !strings.ContainsRune(path, 0) {
		serving := cryptomaterial.KubeAPIServerExternalServingCertDir(cryptomaterial.CertsDirectory(""))
		if path == cryptomaterial.ServingCertPath(serving) || path == cryptomaterial.ServingKeyPath(serving) {
			return nil
		}
		parts := strings.Split(path, string(filepath.Separator))
		if len(parts) == 4 && parts[0] == "resources" && parts[1] == "kubeadmin" && parts[2] != "kubeconfig" && parts[3] == "kubeconfig" {
			return nil
		}
	}
	return fmt.Errorf("path %q is outside the API credential scope", path)
}

func apiOriginalName(index int) string  { return fmt.Sprintf("original-%d", index) }
func apiCandidateName(index int) string { return fmt.Sprintf("candidate-%d", index) }

func openAPIDataDir(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == string(filepath.Separator) {
		return nil, fmt.Errorf("API credential transaction requires an absolute data directory, not the filesystem root")
	}
	root, err := os.Open(string(filepath.Separator))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, missing, err := openAPIParent(root, strings.TrimPrefix(path, string(filepath.Separator)))
	if err != nil {
		return nil, err
	}
	if missing != 0 {
		_ = data.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist}
	}
	return data, nil
}

// openAPIParent walks without following symlinks, returning the deepest existing
// directory and how many of the remaining path components are absent.
func openAPIParent(root *os.File, path string) (*os.File, int, error) {
	parent, err := openAPIAt(root, ".", apiFileDirectory, 0)
	if err != nil {
		return nil, 0, err
	}
	if path == "." {
		return parent, 0, nil
	}
	parts := strings.Split(path, string(filepath.Separator))
	for i, part := range parts {
		next, err := openAPIAt(parent, part, apiFileDirectory, 0)
		if errors.Is(err, os.ErrNotExist) {
			return parent, len(parts) - i, nil
		}
		_ = parent.Close()
		if err != nil {
			return nil, 0, err
		}
		parent = next
	}
	return parent, 0, nil
}

func openAPIAt(dir *os.File, name string, flags int, mode uint32) (*os.File, error) {
	fd, err := unix.Openat(apiFD(dir), name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: filepath.Join(dir.Name(), name), Err: err}
	}
	return os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name)), nil
}

func apiFD(file *os.File) int {
	//nolint:gosec // An open OS file descriptor fits the syscall's signed int argument.
	return int(file.Fd())
}

func openAPIJournal(data *os.File) (*os.File, error) {
	journal, err := openAPIAt(data, apiFileJournal, apiFileDirectory, 0)
	if err != nil {
		return nil, err
	}
	var info unix.Stat_t
	if err := unix.Fstat(apiFD(journal), &info); err != nil {
		_ = journal.Close()
		return nil, err
	}
	if info.Mode&0077 != 0 || int(info.Uid) != os.Geteuid() {
		_ = journal.Close()
		return nil, fmt.Errorf("API credential journal must be owned by the current user and private")
	}
	return journal, nil
}

func openAPIRegular(parent *os.File, name string) (*os.File, error) {
	file, err := openAPIAt(parent, name, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("API credential path %q must be a regular file", file.Name())
	}
	return file, nil
}

func checkAPIRegular(parent *os.File, name string) error {
	var info unix.Stat_t
	if err := unix.Fstatat(apiFD(parent), name, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("API credential path %q must be a regular file", filepath.Join(parent.Name(), name))
	}
	return nil
}

func writeAPIFile(parent *os.File, name string, src io.Reader, metadata *os.File, preserveMode bool) (err error) {
	file, err := openAPIAt(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if _, err := io.Copy(file, src); err != nil {
		return err
	}
	if metadata != nil {
		if preserveMode {
			if err := preserveAPIFileMode(file, metadata); err != nil {
				return err
			}
		}
		if err := matchAPIFileLabel(file, metadata); err != nil {
			return err
		}
	}
	return file.Sync()
}

func preserveAPIFileMode(dst, src *os.File) error {
	var from, to unix.Stat_t
	if err := unix.Fstat(apiFD(src), &from); err != nil {
		return err
	}
	if err := unix.Fstat(apiFD(dst), &to); err != nil {
		return err
	}
	if from.Uid != to.Uid || from.Gid != to.Gid {
		if err := unix.Fchown(apiFD(dst), int(from.Uid), int(from.Gid)); err != nil {
			return err
		}
	}
	return unix.Fchmod(apiFD(dst), from.Mode&07777)
}

// The installed tree normally shares one SELinux type. Retain the old file's
// context for replacements/restores and the parent's context for new paths.
func matchAPIFileLabel(dst, src *os.File) error {
	if !selinux.GetEnabled() {
		return nil
	}
	const label = "security.selinux"
	var want, have [4096]byte
	n, err := unix.Fgetxattr(apiFD(src), label, want[:])
	if err != nil {
		return err
	}
	m, err := unix.Fgetxattr(apiFD(dst), label, have[:])
	if errors.Is(err, unix.ENODATA) {
		m = 0
	} else if err != nil {
		return err
	}
	if !bytes.Equal(want[:n], have[:m]) {
		return unix.Fsetxattr(apiFD(dst), label, want[:n], 0)
	}
	return nil
}

func installAPIFile(journal *os.File, staged string, parent *os.File, name string) error {
	if err := checkAPIRegular(journal, staged); err != nil {
		return err
	}
	if err := unix.Renameat(apiFD(journal), staged, apiFD(parent), name); err != nil {
		return err
	}
	return errors.Join(parent.Sync(), journal.Sync())
}

func unlinkAPIFile(dir *os.File, name string) error {
	err := unix.Unlinkat(apiFD(dir), name, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}

func hasAPIActivation(journal *os.File) (bool, error) {
	file, err := openAPIRegular(journal, apiFilePending)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, file.Close()
}

func markAPIActivation(journal *os.File) error {
	pending, err := hasAPIActivation(journal)
	if err != nil {
		return err
	}
	if !pending {
		if err := writeAPIFile(journal, apiFilePending, bytes.NewReader(nil), nil, false); err != nil {
			return err
		}
	}
	return journal.Sync()
}

func finishAPIActivation(data, journal *os.File) error {
	if err := unix.Unlinkat(apiFD(journal), apiFilePending, 0); err != nil {
		return err
	}
	if err := journal.Sync(); err != nil {
		return err
	}
	_ = discardAPIJournal(data, journal)
	return nil
}

func discardAPIStaging(data *os.File) error {
	journal, err := openAPIJournal(data)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer journal.Close()
	pending, err := hasAPIActivation(journal)
	if err != nil {
		return err
	}
	if pending {
		return &RecoveryError{fmt.Errorf("interrupted API credential activation must be recovered first")}
	}
	return discardAPIJournal(data, journal)
}

func discardAPIJournal(data, journal *os.File) error {
	entries, err := journal.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := unlinkAPIFile(journal, entry.Name()); err != nil {
			return err
		}
	}
	if err := unix.Unlinkat(apiFD(data), apiFileJournal, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return data.Sync()
}
