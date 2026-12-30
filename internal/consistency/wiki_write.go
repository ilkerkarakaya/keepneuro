package consistency

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/ilkerkarakaya/keepneuro/internal/extract"
	"github.com/ilkerkarakaya/keepneuro/internal/workspace"
	"gopkg.in/yaml.v3"
)

// Apply schema changes must not change stored records or the recovery journal.
const IngestApplyVersion = 3
const WikiPreviousDir = "wiki-previous"

type writeDecision uint8

const (
	createWiki writeDecision = iota
	unchangedWiki
	updateWiki
	replaceWiki
)

var errWikiConflict = errors.New("target_conflict")

func canonicalWiki(doc []byte) []byte {
	return bytes.ReplaceAll(doc, []byte("\r\n"), []byte("\n"))
}

// The checksum covers every byte except its own generated line. It is an
// edit detector, not authentication or evidence of human approval.
func sealWiki(doc []byte) []byte {
	hash := sha256HexBytes(canonicalWiki(doc))
	return append([]byte("---\ngenerated_sha256: "+hash+"\n"), doc[4:]...)
}

func planWikiWrite(current, proposed []byte, exists, replace bool) (writeDecision, error) {
	if extract.HasMergeConflict(proposed) || extract.HasMergeConflict(current) {
		return 0, errors.New("unresolved wiki merge conflict")
	}
	if !exists {
		if replace {
			return 0, errors.New("replacement target does not exist")
		}
		return createWiki, nil
	}
	raw := canonicalWiki(current)
	if bytes.Equal(raw, canonicalWiki(proposed)) {
		return unchangedWiki, nil
	}
	content := bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	if bytes.HasPrefix(content, []byte("---\n")) {
		header, _, ok := bytes.Cut(content[4:], []byte("\n---\n"))
		var meta map[string]any
		if !ok || yaml.Unmarshal(header, &meta) != nil || meta == nil {
			return 0, errors.New("invalid wiki frontmatter")
		}
		if marker, found := meta["generated_sha256"]; found {
			stamp, ok := marker.(string)
			if !ok || !isValidHexSHA256(stamp) {
				return 0, errors.New("invalid generated_sha256")
			}
			prefix := "---\ngenerated_sha256: " + stamp + "\n"
			if bytes.HasPrefix(raw, []byte(prefix)) && sha256HexBytes(append([]byte("---\n"), raw[len(prefix):]...)) == stamp {
				return updateWiki, nil
			}
		}
	}
	if replace {
		return replaceWiki, nil
	}
	return 0, errWikiConflict
}

func previousName(rel string) string {
	return sha256HexBytes([]byte(filepath.ToSlash(rel))) + ".bak"
}

// Only machine-local, ordinary directories and regular files are valid.
// Never follow a replacement directory or a link into the project.
func backupWritePath(meta, dir, name string) (string, error) {
	parent := filepath.Join(meta, dir)
	if err := os.Mkdir(parent, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(parent)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("invalid wiki backup directory %q", dir)
	}
	p := filepath.Join(parent, name)
	if f, err := os.Lstat(p); err == nil {
		if !f.Mode().IsRegular() || f.Mode().Perm()&0200 == 0 {
			return "", fmt.Errorf("invalid wiki backup file in %q", dir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return p, nil
}

func stagePrevious(meta, rel, hash string, raw []byte) error {
	dest, err := backupWritePath(meta, WikiPreviousDir, previousName(rel))
	if err != nil {
		return err
	}
	// Test the actual destination before publishing any wiki pages. Staging
	// and retained backups can have different permissions.
	probe, err := os.CreateTemp(filepath.Dir(dest), ".kn-check-*")
	if err != nil {
		return err
	}
	if err := errors.Join(probe.Close(), os.Remove(probe.Name())); err != nil {
		return err
	}
	staged, err := backupWritePath(meta, ingestBackupsDir, hash+".bak")
	if err != nil {
		return err
	}
	return workspace.WriteFileAtomic(staged, raw, 0600)
}

func readPrevious(meta, hash string) ([]byte, error) {
	if !isValidHexSHA256(hash) {
		return nil, errors.New("invalid wiki backup hash")
	}
	root, err := os.OpenRoot(meta)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	_, f, _, err := workspace.OpenNonIgnoredRegularFile(root, meta, ingestBackupsDir+"/"+hash+".bak", extract.MaxDecompressedBytes, nil)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, extract.MaxDecompressedBytes+1))
	if err != nil || int64(len(raw)) > extract.MaxDecompressedBytes || sha256HexBytes(raw) != hash {
		return nil, errors.New("wiki backup verification failed")
	}
	return raw, nil
}

func retainPrevious(meta, rel string, raw []byte) error {
	dest, err := backupWritePath(meta, WikiPreviousDir, previousName(rel))
	if err != nil {
		return err
	}
	return workspace.WriteFileAtomic(dest, raw, 0600)
}

// Retain only the last committed pre-image per normalized target. The
// transaction keeps its staging copy until all backups have been published,
// so a crash during this phase is recoverable without undoing the commit.
func finishWikiCommit(meta, txPath string, tx *ingestTxRecord) error {
	if tx.RetainPrevious {
		for _, e := range tx.Entries {
			if !e.Existed {
				continue
			}
			raw, err := readPrevious(meta, e.PreHash)
			if err != nil {
				return fmt.Errorf("staged previous wiki version unavailable for %q: %w", e.TargetRel, err)
			}
			if err := retainPrevious(meta, e.TargetRel, raw); err != nil {
				return err
			}
		}
	}
	if err := ingestRemoveTxFn(txPath); err == nil || errors.Is(err, os.ErrNotExist) {
		_ = os.RemoveAll(filepath.Join(meta, ingestBackupsDir))
	}
	return nil
}

// FinishPendingWikiCommit handles a crash after publication but before the
// previous version was retained. A normal sync must never revert wiki edits.
func FinishPendingWikiCommit(root, stateDir, meta string) error {
	if _, err := os.Lstat(filepath.Join(meta, ingestTxFile)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	unlock, err := workspace.AcquireProjectLifecycleLock(stateDir, root)
	if err != nil {
		return err
	}
	defer unlock()
	if !workspace.IsTrusted(stateDir, root) {
		return workspace.ErrUntrustedState
	}
	release, err := workspace.AcquireLock(filepath.Join(meta, "ingest.lock"), 5*time.Second)
	if err != nil {
		return err
	}
	defer release()
	tx, path, exists, err := readAndValidateIngestTx(root, meta)
	if err != nil || !exists {
		return err
	}
	if !tx.Committed {
		return errors.New("incomplete wiki transaction: review files before resuming kn ingest --apply")
	}
	return finishWikiCommit(meta, path, tx)
}
