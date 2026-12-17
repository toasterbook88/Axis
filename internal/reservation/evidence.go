package reservation

import (
	"os"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

// currentSource runs under mu. A missing map key is a manually supplied
// numeric limit. A snapshot row with an unknown time has an explicit zero.
func (l *Ledger) currentSource(name string, now time.Time, maxAge time.Duration) bool {
	if l.IsIssuer() && l.issuer.sealed.Load() {
		return false
	}
	at, fromSnapshot := l.nodeObserved[name]
	if !fromSnapshot {
		return !l.IsIssuer()
	}
	if maxAge <= 0 || maxAge > models.CoreMaxAge {
		maxAge = models.CoreMaxAge
	}
	return models.EvidenceCurrent(at, now, maxAge)
}

// A directory sync can fail after replacement. Read through the same binding
// while still holding the writer lock. If recovery itself fails we retain the
// tentative charge conservatively and still report failure to the caller.
func (l *Ledger) readAfterWriteFailure(path string, store *ManagedLedger, root *os.Root) ([]*Entry, error) {
	if store == nil {
		records, err := l.readPersisted(path)
		if !l.IsIssuer() && os.IsNotExist(err) {
			return nil, nil
		}
		return records, err
	}
	data, err := store.read(root)
	if err != nil {
		return nil, err
	}
	return decodeEntries(data)
}
