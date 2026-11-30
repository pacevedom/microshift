//nolint:testpackage // Exercise interruption between individual journal operations.
package certificates

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openshift/microshift/pkg/util/cryptomaterial"
	"github.com/stretchr/testify/require"
)

const (
	apiTestAdminRoot    = "resources/kubeadmin/kubeconfig"
	apiTestRemove       = "resources/kubeadmin/old.example/kubeconfig"
	apiTestAdd          = "resources/kubeadmin/new.example/kubeconfig"
	apiTestUndeleted    = "resources/kubeadmin/old.example/keep"
	apiTestAbsentDelete = "resources/kubeadmin/absent.example/kubeconfig"
)

func testAPIServingFiles() (cert, key string) {
	dir := cryptomaterial.KubeAPIServerExternalServingCertDir(cryptomaterial.CertsDirectory(""))
	return cryptomaterial.ServingCertPath(dir), cryptomaterial.ServingKeyPath(dir)
}

func writeTestAPIFile(t *testing.T, root, relative, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, relative)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte(content), mode))
}

func requireTestAPIFile(t *testing.T, root, relative, content string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, relative))
	require.NoError(t, err)
	require.Equal(t, content, string(raw))
}

func testAPIFileInfo(t *testing.T, dataDir, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(filepath.Join(dataDir, path))
	require.NoError(t, err)
	return info
}

func TestAPIFileTransactionScope(t *testing.T) {
	for _, commit := range []bool{false, true} {
		name := "rollback"
		if commit {
			name = "commit"
		}
		t.Run(name, func(t *testing.T) {
			dataDir := t.TempDir()
			cert, key := testAPIServingFiles()
			unrelatedCert := filepath.Join(filepath.Dir(cert), "unrelated")
			writeTestAPIFile(t, dataDir, cert, "old serving cert", 0644)
			writeTestAPIFile(t, dataDir, key, "same key", 0600)
			writeTestAPIFile(t, dataDir, apiTestAdminRoot, "local kubeconfig", 0600)
			writeTestAPIFile(t, dataDir, apiTestRemove, "old kubeconfig", 0600)
			writeTestAPIFile(t, dataDir, apiTestUndeleted, "unrelated host file", 0600)
			writeTestAPIFile(t, dataDir, unrelatedCert, "unrelated certificate file", 0600)
			local := testAPIFileInfo(t, dataDir, apiTestAdminRoot)
			oldCert := testAPIFileInfo(t, dataDir, cert)
			oldKey := testAPIFileInfo(t, dataDir, key)

			tx, err := PrepareAPIFileTransaction(dataDir, map[string][]byte{
				cert:                []byte("new serving cert"),
				key:                 []byte("same key"),
				apiTestRemove:       nil,
				apiTestAdd:          []byte("new kubeconfig"),
				apiTestAbsentDelete: nil,
			})
			require.NoError(t, err)
			pending, err := PendingAPIFileTransaction(dataDir)
			require.NoError(t, err)
			require.False(t, pending)
			require.Equal(t, os.FileMode(0700), testAPIFileInfo(t, dataDir, apiFileJournal).Mode().Perm())
			require.True(t, os.SameFile(oldCert, testAPIFileInfo(t, dataDir, cert)))
			requireTestAPIFile(t, dataDir, cert, "old serving cert")
			requireTestAPIFile(t, dataDir, apiTestRemove, "old kubeconfig")
			require.NoDirExists(t, filepath.Join(dataDir, filepath.Dir(apiTestAdd)))

			require.NoError(t, tx.Activate())
			pending, err = PendingAPIFileTransaction(dataDir)
			require.NoError(t, err)
			require.True(t, pending)
			requireTestAPIFile(t, dataDir, cert, "new serving cert")
			requireTestAPIFile(t, dataDir, apiTestAdd, "new kubeconfig")
			require.Equal(t, os.FileMode(0600), testAPIFileInfo(t, dataDir, cert).Mode().Perm())
			require.Equal(t, os.FileMode(0600), testAPIFileInfo(t, dataDir, apiTestAdd).Mode().Perm())
			require.NoFileExists(t, filepath.Join(dataDir, apiTestRemove))
			require.NoDirExists(t, filepath.Join(dataDir, filepath.Dir(apiTestAbsentDelete)))
			if commit {
				require.NoError(t, tx.Finalize())
				require.NoError(t, RecoverAPIFileTransaction(dataDir))
				requireTestAPIFile(t, dataDir, cert, "new serving cert")
				requireTestAPIFile(t, dataDir, apiTestAdd, "new kubeconfig")
				require.NoFileExists(t, filepath.Join(dataDir, apiTestRemove))
			} else {
				require.NoError(t, tx.Rollback())
				require.NoError(t, tx.Rollback())
				requireTestAPIFile(t, dataDir, cert, "old serving cert")
				require.Equal(t, os.FileMode(0644), testAPIFileInfo(t, dataDir, cert).Mode().Perm())
				requireTestAPIFile(t, dataDir, apiTestRemove, "old kubeconfig")
				require.NoDirExists(t, filepath.Join(dataDir, filepath.Dir(apiTestAdd)))
			}
			require.NoDirExists(t, filepath.Join(dataDir, apiFileJournal))
			requireTestAPIFile(t, dataDir, apiTestUndeleted, "unrelated host file")
			requireTestAPIFile(t, dataDir, unrelatedCert, "unrelated certificate file")
			require.True(t, os.SameFile(local, testAPIFileInfo(t, dataDir, apiTestAdminRoot)))
			require.True(t, os.SameFile(oldKey, testAPIFileInfo(t, dataDir, key)))
		})
	}
}

func TestAPIFileTransactionNoChanges(t *testing.T) {
	dataDir := t.TempDir()
	cert, _ := testAPIServingFiles()
	writeTestAPIFile(t, dataDir, cert, "unchanged", 0600)
	old := testAPIFileInfo(t, dataDir, cert)
	tx, err := PrepareAPIFileTransaction(dataDir, map[string][]byte{cert: []byte("unchanged"), apiTestAbsentDelete: nil})
	require.NoError(t, err)
	require.NoError(t, tx.Activate())
	require.NoError(t, tx.Finalize())
	require.True(t, os.SameFile(old, testAPIFileInfo(t, dataDir, cert)))
	require.NoDirExists(t, filepath.Join(dataDir, apiFileJournal))
}

func TestRecoverAPIFileTransaction(t *testing.T) {
	for _, state := range []string{"staged", "partially activated", "partially restored"} {
		t.Run(state, func(t *testing.T) {
			dataDir := t.TempDir()
			cert, key := testAPIServingFiles()
			writeTestAPIFile(t, dataDir, cert, "old serving cert", 0600)
			writeTestAPIFile(t, dataDir, key, "old serving key", 0600)
			tx, err := PrepareAPIFileTransaction(dataDir, map[string][]byte{
				cert:       []byte("new serving cert"),
				key:        nil,
				apiTestAdd: []byte("new kubeconfig"),
			})
			require.NoError(t, err)
			switch state {
			case "partially activated":
				require.NoError(t, tx.withJournal(func(data, journal *os.File) error {
					require.NoError(t, markAPIActivation(journal))
					for i, change := range tx.changes[:2] {
						require.NoError(t, applyAPIFile(data, journal, i, change))
					}
					return nil
				}))
				requireTestAPIFile(t, dataDir, cert, "new serving cert")
				require.NoFileExists(t, filepath.Join(dataDir, key))
				_, err := PrepareAPIFileTransaction(dataDir, nil)
				var needRecovery *RecoveryError
				require.ErrorAs(t, err, &needRecovery)
			case "partially restored":
				require.NoError(t, tx.Activate())
				require.NoError(t, tx.withJournal(func(data, journal *os.File) error {
					i := len(tx.changes) - 1
					return restoreAPIFile(data, journal, i, tx.changes[i])
				}))
				require.NoDirExists(t, filepath.Join(dataDir, "resources"))
			}
			require.NoError(t, RecoverAPIFileTransaction(dataDir))
			require.NoError(t, RecoverAPIFileTransaction(dataDir))
			requireTestAPIFile(t, dataDir, cert, "old serving cert")
			requireTestAPIFile(t, dataDir, key, "old serving key")
			require.NoDirExists(t, filepath.Join(dataDir, "resources"))
			require.NoDirExists(t, filepath.Join(dataDir, apiFileJournal))
		})
	}
}

func TestAPIFileTransactionFinalizeErrorRemainsRollbackable(t *testing.T) {
	dataDir := t.TempDir()
	cert, _ := testAPIServingFiles()
	writeTestAPIFile(t, dataDir, cert, "old serving cert", 0600)
	tx, err := PrepareAPIFileTransaction(dataDir, map[string][]byte{cert: []byte("new serving cert")})
	require.NoError(t, err)
	require.NoError(t, tx.Activate())
	// Model a missing marker with original artifacts still present, as can
	// happen when fsync fails after the marker was unlinked.
	require.NoError(t, os.Remove(filepath.Join(dataDir, apiFileJournal, apiFilePending)))
	require.ErrorIs(t, tx.Finalize(), os.ErrNotExist)
	require.NoError(t, tx.Rollback())
	requireTestAPIFile(t, dataDir, cert, "old serving cert")
	require.NoDirExists(t, filepath.Join(dataDir, apiFileJournal))
}

func TestAPIFileTransactionFinalizeCommitsDespiteCleanupError(t *testing.T) {
	dataDir := t.TempDir()
	cert, _ := testAPIServingFiles()
	writeTestAPIFile(t, dataDir, cert, "old serving cert", 0600)
	tx, err := PrepareAPIFileTransaction(dataDir, map[string][]byte{cert: []byte("new serving cert")})
	require.NoError(t, err)
	require.NoError(t, tx.Activate())
	// Journal cleanup only unlinks files; an unexpected directory keeps the
	// journal from being cleaned but cannot change the activation decision.
	obstacle := filepath.Join(dataDir, apiFileJournal, "unexpected-dir")
	require.NoError(t, os.Mkdir(obstacle, 0700))
	require.NoError(t, tx.Finalize())
	pending, err := PendingAPIFileTransaction(dataDir)
	require.NoError(t, err)
	require.False(t, pending)
	require.DirExists(t, obstacle)
	requireTestAPIFile(t, dataDir, cert, "new serving cert")
	require.NoError(t, os.Remove(obstacle))
	require.NoError(t, RecoverAPIFileTransaction(dataDir))
	require.NoDirExists(t, filepath.Join(dataDir, apiFileJournal))
	requireTestAPIFile(t, dataDir, cert, "new serving cert")
}

func TestAPIFileTransactionRejectsUnsafePaths(t *testing.T) {
	unsafe := []string{
		"/resources/kubeadmin/remote.example/kubeconfig",
		"resources/kubeadmin/../kubeadmin/remote.example/kubeconfig",
		"resources/kubeadmin/remote.example//kubeconfig",
		"resources/kubeadmin/remote.example/other",
		"resources/kubeadmin/remote.example/deeper/kubeconfig",
		apiTestAdminRoot,
		apiTestAdminRoot + "/kubeconfig",
		"certs/kube-apiserver-external-signer/ca.crt",
	}
	for _, path := range unsafe {
		t.Run(path, func(t *testing.T) {
			dataDir := t.TempDir()
			_, err := PrepareAPIFileTransaction(dataDir, map[string][]byte{path: []byte("invalid")})
			require.Error(t, err)
			require.NoDirExists(t, filepath.Join(dataDir, apiFileJournal))
			require.NoFileExists(t, filepath.Join(dataDir, apiTestAdminRoot))
		})
	}
}

func TestAPIFileTransactionRejectsSymlinks(t *testing.T) {
	for _, kind := range []string{"data ancestor", "active parent", "active file", "journal", "backup", "candidate"} {
		t.Run(kind, func(t *testing.T) {
			dataDir := t.TempDir()
			outside := t.TempDir()
			writeTestAPIFile(t, outside, "keep", "not ours", 0600)
			if kind == "backup" || kind == "candidate" {
				writeTestAPIFile(t, dataDir, apiTestAdd, "original", 0600)
				tx, err := PrepareAPIFileTransaction(dataDir, map[string][]byte{apiTestAdd: []byte("replacement")})
				require.NoError(t, err)
				staged := apiCandidateName(0)
				if kind == "backup" {
					require.NoError(t, tx.Activate())
					staged = apiOriginalName(0)
				}
				staged = filepath.Join(dataDir, apiFileJournal, staged)
				require.NoError(t, os.Remove(staged))
				require.NoError(t, os.Symlink(filepath.Join(outside, "keep"), staged))
				if kind == "backup" {
					var needRecovery *RecoveryError
					require.ErrorAs(t, RecoverAPIFileTransaction(dataDir), &needRecovery)
					requireTestAPIFile(t, dataDir, apiTestAdd, "replacement")
				} else {
					require.Error(t, tx.Activate())
					requireTestAPIFile(t, dataDir, apiTestAdd, "original")
					require.NoError(t, tx.Rollback())
				}
			} else {
				switch kind {
				case "data ancestor":
					require.NoError(t, os.Mkdir(filepath.Join(outside, "data"), 0700))
					require.NoError(t, os.Symlink(outside, filepath.Join(dataDir, "linked")))
					dataDir = filepath.Join(dataDir, "linked", "data")
				case "active parent":
					require.NoError(t, os.Symlink(outside, filepath.Join(dataDir, "resources")))
				case "active file":
					path := filepath.Join(dataDir, apiTestAdd)
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
					require.NoError(t, os.Symlink(filepath.Join(outside, "keep"), path))
				case "journal":
					require.NoError(t, os.Symlink(outside, filepath.Join(dataDir, apiFileJournal)))
					require.Error(t, RecoverAPIFileTransaction(dataDir))
				}
				_, err := PrepareAPIFileTransaction(dataDir, map[string][]byte{apiTestAdd: []byte("replacement")})
				require.Error(t, err)
			}
			requireTestAPIFile(t, outside, "keep", "not ours")
		})
	}
}
