package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
)

var ErrReceiptBacking = errors.New("replacement receipts require a verified, physically allocated filesystem backing")

const (
	receiptBankBytes int64 = 64 << 10
	arenaHeaderBytes int64 = 4096
	arenaSchema            = "axis.engine-replacement-allocation/v1"
)

type ReplacementReceiptAllocation struct {
	ID              string `json:"id"`
	PairID          string `json:"pair_id"`
	DecisionSHA256  string `json:"decision_sha256"`
	OperationID     string `json:"operation_id"`
	ControllerBytes int64  `json:"controller_bytes"`
	NativeBytes     int64  `json:"native_bytes"`
}

type receiptArenaIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

type allocationState struct {
	Schema     string                       `json:"schema"`
	Allocation ReplacementReceiptAllocation `json:"allocation"`
	AdmittedAt *time.Time                   `json:"admitted_at,omitempty"`
	Arenas     [2]receiptArenaIdentity      `json:"arenas"`
}

type arenaStage struct {
	stage, alias string
}

// Every stage is single assignment. Subsequent attempts and continuations need
// their own allocation. Per-alias records keep later writes bounded even for a
// large signed route vector. The two banks include both copies and framing.
func receiptLayout(intent ReplacementIntent) [2][]arenaStage {
	var layout [2][]arenaStage
	for _, stage := range []string{"predecessor-fence", "capacity", "drain", "readiness", "terminal-inference", "active", "controller-exit", "controller-fence", "controller-close"} {
		layout[0] = append(layout[0], arenaStage{stage: stage})
	}
	for _, route := range intent.RouteEffects {
		for _, stage := range []string{"withdrawal", "tombstone", "restore", "restore-verification", "cleanup", "cleanup-verification"} {
			layout[0] = append(layout[0], arenaStage{stage: stage, alias: route.Alias})
		}
	}
	for _, stage := range []string{"native-acceptance", "native-job", "native-activation", "native-exit", "native-fence", "native-close"} {
		layout[1] = append(layout[1], arenaStage{stage: stage})
	}
	return layout
}

func receiptAllocation(pair replacementPair, rec replacementClaimRecord) ReplacementReceiptAllocation {
	layout := receiptLayout(rec.Intent)
	key := digest([]byte(arenaSchema + "\x00" + pair.controller.PairID + "\x00" + rec.Intent.NativeEffectID))
	return ReplacementReceiptAllocation{ID: key, PairID: pair.controller.PairID, DecisionSHA256: rec.Intent.DecisionSHA256, OperationID: rec.Intent.OperationID,
		ControllerBytes: arenaHeaderBytes + 2*receiptBankBytes*int64(len(layout[0])), NativeBytes: arenaHeaderBytes + 2*receiptBankBytes*int64(len(layout[1]))}
}

func arenaPath(owner storeOwner, a ReplacementReceiptAllocation) string {
	return owner.path + ".receipts." + strings.TrimPrefix(a.ID, "sha256:")
}

func arenaHeader(a ReplacementReceiptAllocation, owner int) []byte {
	body := fmt.Sprintf("%s\n%s\n%d\n", arenaSchema, a.ID, owner)
	b := make([]byte, arenaHeaderBytes)
	copy(b, body)
	return b
}

func arenaSize(a ReplacementReceiptAllocation, owner int) int64 {
	if owner == 0 {
		return a.ControllerBytes
	}
	return a.NativeBytes
}

func arenaIdentity(file *os.File) (receiptArenaIdentity, error) {
	info, err := file.Stat()
	if err != nil {
		return receiptArenaIdentity{}, err
	}
	if !privateStoreFile(info) {
		return receiptArenaIdentity{}, ErrJournal
	}
	stat := info.Sys().(*syscall.Stat_t)
	return receiptArenaIdentity{Device: uint64(stat.Dev), Inode: uint64(stat.Ino)}, nil
}

func (s replacementStore) openArena(a ReplacementReceiptAllocation, owner int) (*os.File, receiptArenaIdentity, error) {
	var zero receiptArenaIdentity
	o := s.owners[owner]
	root, err := o.open()
	if err != nil {
		return nil, zero, err
	}
	defer root.Close()
	file, err := root.OpenFile(filepath.Base(arenaPath(o, a)), os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, zero, err
	}
	id, err := arenaIdentity(file)
	if err == nil {
		err = verifyReceiptBlocks(file, arenaSize(a, owner))
	}
	if err == nil {
		b := make([]byte, arenaHeaderBytes)
		if _, err = file.ReadAt(b, 0); err == nil && !bytes.Equal(b, arenaHeader(a, owner)) {
			err = ErrJournal
		}
	}
	if err == nil {
		err = s.checkOwners()
	}
	if err != nil {
		file.Close()
		return nil, zero, err
	}
	return file, id, nil
}

// createArena stages only in a private, deterministic scratch name. A crash
// there cannot publish a partial arena. An existing published arena is never
// truncated or repurposed. Both owner locks are held.
func (s replacementStore) createArena(a ReplacementReceiptAllocation, owner int, allocate func(*os.File, int64) error) (receiptArenaIdentity, error) {
	var zero receiptArenaIdentity
	o := s.owners[owner]
	path := arenaPath(o, a)
	file, id, err := s.openArena(a, owner)
	if err == nil {
		file.Close()
		return id, s.syncParent(path)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return zero, err
	}
	root, err := o.open()
	if err != nil {
		return zero, err
	}
	defer root.Close()
	name := filepath.Base(path)
	tmp := name + ".allocating"
	if info, err := root.Lstat(tmp); err == nil {
		if !privateStoreFile(info) {
			return zero, ErrJournal
		}
		if err := root.Remove(tmp); err != nil {
			return zero, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return zero, err
	}
	out, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, persist.PrivateFileMode)
	if err != nil {
		return zero, err
	}
	defer out.Close()
	defer root.Remove(tmp)
	size := arenaSize(a, owner)
	if err := allocate(out, size); err != nil {
		return zero, err
	}
	if _, err := out.WriteAt(arenaHeader(a, owner), 0); err != nil {
		return zero, err
	}
	if err := out.Sync(); err != nil {
		return zero, err
	}
	if err := verifyReceiptBlocks(out, size); err != nil {
		return zero, err
	}
	id, err = arenaIdentity(out)
	if err != nil {
		return zero, err
	}
	if err := s.checkOwners(); err != nil {
		return zero, err
	}
	if err := root.Rename(tmp, name); err != nil {
		return zero, err
	}
	return id, s.syncParent(path)
}

// The native owner keeps the immutable admission independently from the
// controller's recoverable pending/ready marker. A partial restore of that
// marker cannot bind this attempt to fresh empty files.
func (s replacementStore) allocationSeal(a ReplacementReceiptAllocation) (allocationState, error) {
	var state allocationState
	path := arenaPath(s.owners[1], a) + ".admission"
	data, err := s.read(path)
	if err != nil {
		return state, err
	}
	if persist.DecodeStrictJSON(data, &state) != nil || state.Schema != arenaSchema || state.Allocation != a || state.AdmittedAt == nil || state.AdmittedAt.IsZero() {
		return state, ErrJournal
	}
	for _, id := range state.Arenas {
		if id.Inode == 0 {
			return state, ErrJournal
		}
	}
	return state, s.syncParent(path)
}

func (s replacementStore) readAllocation(a ReplacementReceiptAllocation) (allocationState, error) {
	var state allocationState
	path := arenaPath(s.owners[0], a) + ".json"
	b, err := s.read(path)
	if err != nil {
		return state, err
	}
	if persist.DecodeStrictJSON(b, &state) != nil || state.Schema != arenaSchema || state.Allocation != a {
		return state, ErrJournal
	}
	var zero [2]receiptArenaIdentity
	if state.AdmittedAt == nil && state.Arenas != zero {
		return state, ErrJournal
	}
	if state.AdmittedAt != nil {
		seal, err := s.allocationSeal(a)
		if err != nil {
			return state, fmt.Errorf("%w: missing or invalid admission seal: %v", ErrJournal, err)
		}
		if !state.AdmittedAt.Equal(*seal.AdmittedAt) || state.Arenas != seal.Arenas {
			return state, ErrJournal
		}
	}
	return state, s.syncParent(path)
}

func (s replacementStore) verifyArenas(state allocationState) error {
	if state.AdmittedAt == nil {
		return ErrReceiptBacking
	}
	for i, expected := range state.Arenas {
		f, id, err := s.openArena(state.Allocation, i)
		if err != nil {
			return err
		}
		f.Close()
		if id != expected {
			return ErrJournal
		}
	}
	return nil
}

// ReserveReplacementReceipts admits storage for a previously claimed first
// successor. It records the verified data extents and file identities for both
// owners before any effect is eligible. Lookup after admission never allocates.
func (p *Preparer) ReserveReplacementReceipts(ctx context.Context, historyPath string, decision, signature []byte) (ReplacementReceiptAllocation, error) {
	var zero ReplacementReceiptAllocation
	if len(decision) > maxApproval || len(signature) != ed25519.SignatureSize {
		return zero, ErrApproval
	}
	raw, sig := slices.Clone(decision), slices.Clone(signature)
	d, err := p.decodeReplacement(raw, sig)
	if err != nil {
		return zero, err
	}
	s, err := p.replacementStore(historyPath)
	if err != nil {
		return zero, err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return zero, err
	}
	defer unlock()
	controller, err := s.read(p.path)
	if err != nil {
		return zero, err
	}
	pair, err := s.selected(controller)
	if err != nil {
		return zero, err
	}
	rec, ok := pair.claims.Records[d.OperationID]
	if !ok || !bytes.Equal(raw, rec.Decision) || !bytes.Equal(sig, rec.Signature) {
		return zero, ErrConflict
	}
	native, err := s.h.decode(pair.native.Original)
	if err != nil {
		return zero, err
	}
	hold, err := p.firstReplacementAuthority(pair.controller.Original, native, d)
	if err != nil {
		return zero, err
	}
	if err := p.checkRetained(hold, d); err != nil {
		return zero, err
	}
	return s.reserveArenas(ctx, receiptAllocation(pair, rec), d, allocateReceiptBlocks)
}

// Reclaim only unused staging files from an unsealed allocation. Every
// receipt bank must still be empty, including a partially written frame.
// An ambiguous or previously admitted attempt retains its evidence.
func (s replacementStore) discardUnusedArenas(a ReplacementReceiptAllocation) error {
	if _, err := s.allocationSeal(a); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		return ErrJournal
	}
	b := make([]byte, 64<<10)
	for owner, o := range s.owners {
		path := arenaPath(o, a)
		file, id, err := s.openArena(a, owner)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		root, err := o.open()
		if err != nil {
			if file != nil {
				file.Close()
			}
			return err
		}
		defer root.Close()
		if file != nil {
			defer file.Close()
			body := io.NewSectionReader(file, arenaHeaderBytes, arenaSize(a, owner)-arenaHeaderBytes)
			for {
				n, err := body.Read(b)
				if !zeroSlotBytes(b[:n]) {
					return ErrJournal
				}
				if err == io.EOF {
					break
				}
				if err != nil {
					return err
				}
			}
			info, err := root.Lstat(filepath.Base(path))
			if err != nil {
				return err
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || uint64(stat.Dev) != id.Device || uint64(stat.Ino) != id.Inode {
				return ErrJournal
			}
			if err := root.Remove(filepath.Base(path)); err != nil {
				return err
			}
		}
		tmp := filepath.Base(path) + ".allocating"
		if info, err := root.Lstat(tmp); err == nil {
			if !privateStoreFile(info) {
				return ErrJournal
			}
			if err := root.Remove(tmp); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := s.syncParent(path); err != nil {
			return err
		}
	}
	return nil
}

func (s replacementStore) reserveArenas(ctx context.Context, a ReplacementReceiptAllocation, d ReplacementDecision, allocate func(*os.File, int64) error) (ReplacementReceiptAllocation, error) {
	var zero ReplacementReceiptAllocation
	path := arenaPath(s.owners[0], a) + ".json"
	state, err := s.readAllocation(a)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return zero, err
	}
	if !missing && state.AdmittedAt != nil {
		if state.AdmittedAt.Before(d.IssuedAt) || !state.AdmittedAt.Before(d.ExpiresAt) {
			return zero, ErrJournal
		}
		if err := s.verifyArenas(state); err != nil {
			return zero, err
		}
		return a, ctx.Err()
	}
	// Lost final publication or restored pending state: repair only from the
	// immutable seal and both original, physically qualified arena inodes.
	seal, sealErr := s.allocationSeal(a)
	if sealErr == nil {
		if missing || seal.AdmittedAt.Before(d.IssuedAt) || !seal.AdmittedAt.Before(d.ExpiresAt) {
			return zero, ErrJournal
		}
		if err := s.verifyArenas(seal); err != nil {
			return zero, err
		}
		if err := s.writeJSON(path, seal); err != nil {
			return zero, err
		}
		return a, ctx.Err()
	}
	if !errors.Is(sealErr, os.ErrNotExist) {
		return zero, sealErr
	}
	checkWindow := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := s.p.now()
		if now.Before(d.IssuedAt) || !now.Before(d.ExpiresAt) {
			return ErrExpired
		}
		return nil
	}
	if err := checkWindow(); err != nil {
		if !missing {
			err = errors.Join(err, s.discardUnusedArenas(a))
		}
		return zero, err
	}
	if missing {
		for i, owner := range s.owners {
			f, _, err := s.openArena(a, i)
			if err == nil {
				f.Close()
				return zero, ErrJournal
			}
			if !errors.Is(err, os.ErrNotExist) {
				return zero, err
			}
			if err := s.syncParent(arenaPath(owner, a)); err != nil {
				return zero, err
			}
		}
		state = allocationState{Schema: arenaSchema, Allocation: a}
		if err := s.writeJSON(path, state); err != nil {
			return zero, err
		}
	}
	for i := range s.owners {
		if err := checkWindow(); err != nil {
			return zero, errors.Join(err, s.discardUnusedArenas(a))
		}
		id, err := s.createArena(a, i, allocate)
		if err != nil {
			return zero, errors.Join(err, s.discardUnusedArenas(a))
		}
		state.Arenas[i] = id
	}
	now := s.p.now().UTC()
	if now.Before(d.IssuedAt) || !now.Before(d.ExpiresAt) {
		return zero, errors.Join(ErrExpired, s.discardUnusedArenas(a))
	}
	if err := ctx.Err(); err != nil {
		return zero, errors.Join(err, s.discardUnusedArenas(a))
	}
	state.AdmittedAt = &now
	if err := s.verifyArenas(state); err != nil {
		return zero, err
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return zero, err
	}
	if err := s.immutable(arenaPath(s.owners[1], a)+".admission", encoded); err != nil {
		return zero, err
	}
	if err := s.writeJSON(path, state); err != nil {
		return zero, err
	}
	return a, nil
}

// The caller holds both owner locks and supplies a selected pair. Slots never
// create, truncate or replace storage; all read/write offsets are bounded.
func (s replacementStore) withReceiptSlot(pair replacementPair, claim replacementClaimRecord, stage, alias string, use func(*os.File, int64, int64, string) error) error {
	rec, ok := pair.claims.Records[claim.Intent.OperationID]
	if !ok || !bytes.Equal(claim.Decision, rec.Decision) || !bytes.Equal(claim.Signature, rec.Signature) {
		return ErrConflict
	}
	a := receiptAllocation(pair, rec)
	state, err := s.readAllocation(a)
	if err != nil {
		return err
	}
	if err := s.verifyArenas(state); err != nil {
		return err
	}
	for owner, slots := range receiptLayout(rec.Intent) {
		for i, slot := range slots {
			if slot.stage != stage || slot.alias != alias {
				continue
			}
			f, id, err := s.openArena(a, owner)
			if err != nil {
				return err
			}
			defer f.Close()
			if id != state.Arenas[owner] {
				return ErrJournal
			}
			key := digest([]byte(arenaSchema + "\x00" + a.ID + "\x00" + stage + "\x00" + alias))
			if err := use(f, arenaHeaderBytes+int64(i)*2*receiptBankBytes, receiptBankBytes, key); err != nil {
				return err
			}
			return s.checkOwners()
		}
	}
	return ErrConflict
}
