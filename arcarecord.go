package main

// Reading an Arca coin record's own leaf. A coin's record is the binary form
// of arca's CoinRecord (covenant/src/transfer.rs, `write` and `read`): a
// version byte, then one record. Version 1 is the plain form; version 2 is
// written when an input in the record has its owner's exit, and adds a flag
// after each input's signatures. Both are read, with every record tag arca
// has written: a batch leaf (0), a board (2), an accumulator slot (6), a fill
// (4), and a transfer whose tag names its leaf's template (1 vtxo-1, 3
// htlc-1, 5 and 9 landing, 7 enclave-1, 8 vtxo-2, 10 htlc-2). A transfer's record writes the full records
// of the coins it spent before its own leaf, so the owner key and nonce of
// every coin in its history appear in it, ahead of its own. Searching the
// bytes for a code's owner key and nonce therefore finds the history as
// readily as the coin. ownLeaf instead reads the record field by field as
// the wallet reads it, skipping the history by its structure, and gives the
// owner key and nonce at the place of the coin's own leaf: what the payer's
// wallet wrote as the receiver, and what the receiving wallet checked before
// it accepted the coin. Nothing in the history, the outputs or the terms
// after the leaf is ever read as an owner, whatever bytes a payer puts
// there, and a record that does not parse to its last byte gives nothing.

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
)

// The limits arca's reader enforces (transfer.rs, leaf.rs, offboard.rs,
// landing.rs).
const (
	coinRecordVersion     = 1
	coinRecordVersionExit = 2
	recMaxHops            = 16
	recMaxInputs          = 16
	recMaxOutputs         = 4
	recMaxFillOutputs     = 4
	recMaxDestination     = 10_000
	recProgramBytes       = 20
)

var errRecord = errors.New("not a coin record this reader knows")

type recReader struct {
	b     []byte
	pos   int
	v2    bool // format version 2: an exit flag after each input
	reset func(recLeaf) bool
}

func (r *recReader) take(n int) ([]byte, error) {
	if n < 0 || r.pos+n > len(r.b) {
		return nil, errRecord
	}
	s := r.b[r.pos : r.pos+n]
	r.pos += n
	return s, nil
}

func (r *recReader) skip(n int) error { _, err := r.take(n); return err }

func (r *recReader) u8() (int, error) {
	s, err := r.take(1)
	if err != nil {
		return 0, err
	}
	return int(s[0]), nil
}

func (r *recReader) u16() (int, error) {
	s, err := r.take(2)
	if err != nil {
		return 0, err
	}
	return int(binary.LittleEndian.Uint16(s)), nil
}

// compactSize is Bitcoin's compact size, as arca writes it.
func (r *recReader) compactSize() (uint64, error) {
	n, err := r.u8()
	if err != nil {
		return 0, err
	}
	var s []byte
	switch n {
	case 0xfd:
		s, err = r.take(2)
		if err == nil {
			return uint64(binary.LittleEndian.Uint16(s)), nil
		}
	case 0xfe:
		s, err = r.take(4)
		if err == nil {
			return uint64(binary.LittleEndian.Uint32(s)), nil
		}
	case 0xff:
		s, err = r.take(8)
		if err == nil {
			return binary.LittleEndian.Uint64(s), nil
		}
	default:
		return uint64(n), nil
	}
	return 0, err
}

// recLeaf is a coin's own leaf: its owner key (empty for a leaf a fill
// credits back to its maker, which names a nonce only) and nonce, in hex.
type recLeaf struct {
	Owner, Nonce string
}

// ownLeaf reads the owner key and nonce of the coin a record is the record
// of, as the library's CoinRecord::owner names them, with one difference: a
// fill's leaf credited back to its maker, or its rest, names the nonce only
// (the library takes the key from the order's terms, which this reader does
// not decode), so it pays no code and is logged once as paying none. err is
// set for a record this reader cannot read to its last byte, which is never
// matched to anything.
func ownLeaf(raw []byte) (l recLeaf, named bool, err error) {
	l, named, _, err = inspectRecord(raw)
	return l, named, err
}

// inspectRecord reports the coin's own leaf and swap history only after
// reading the complete record, including every input's record.
func inspectRecord(raw []byte) (l recLeaf, named bool, swapped bool, err error) {
	return inspectRecordExcluding(raw, nil)
}

// inspectRecordExcluding ignores swap history through matching input leaves.
// The paying coin's own leaf never triggers a reset.
func inspectRecordExcluding(raw []byte, reset func(recLeaf) bool) (l recLeaf, named bool, swapped bool, err error) {
	r := &recReader{b: raw, reset: reset}
	v, err := r.u8()
	if err != nil || (v != coinRecordVersion && v != coinRecordVersionExit) {
		return recLeaf{}, false, false, errRecord
	}
	r.v2 = v == coinRecordVersionExit
	own, _, swapped, err := r.record(0)
	if err != nil || r.pos != len(r.b) {
		return recLeaf{}, false, false, errRecord
	}
	if own == nil {
		return recLeaf{}, false, swapped, nil
	}
	return *own, true, swapped, nil
}

// record reads one record and returns its own leaf, tag and swap history.
func (r *recReader) record(depth int) (*recLeaf, int, bool, error) {
	if depth > recMaxHops {
		return nil, 0, false, errRecord
	}
	tag, err := r.u8()
	if err != nil {
		return nil, 0, false, err
	}
	own, swapped, err := r.body(tag, depth)
	if depth >= 1 && r.reset != nil && own != nil && r.reset(*own) {
		swapped = false
	}
	return own, tag, swapped, err
}

func (r *recReader) body(tag, depth int) (*recLeaf, bool, error) {
	switch tag {
	case 0: // a round's leaf: u16 length, the leaf record, preimage, authorisations
		n, err := r.u16()
		if err != nil {
			return nil, false, err
		}
		leaf, err := r.take(n)
		if err != nil {
			return nil, false, err
		}
		if err := r.skip(32); err != nil {
			return nil, false, err
		}
		k, err := r.u8()
		if err != nil {
			return nil, false, err
		}
		if err := r.skip(k * (64 + 4)); err != nil {
			return nil, false, err
		}
		own, err := innerLeaf(leaf)
		return own, false, err
	case 6: // an accumulator slot: u16 length, its record, preimage, signature, time
		n, err := r.u16()
		if err != nil {
			return nil, false, err
		}
		slot, err := r.take(n)
		if err != nil {
			return nil, false, err
		}
		if err := r.skip(32 + 64 + 4); err != nil {
			return nil, false, err
		}
		own, err := innerLeaf(slot)
		return own, false, err
	case 2: // a board: u16 length, its record
		n, err := r.u16()
		if err != nil {
			return nil, false, err
		}
		board, err := r.take(n)
		if err != nil {
			return nil, false, err
		}
		own, err := innerLeaf(board)
		return own, false, err
	case 1, 3, 5, 7, 8, 9, 10: // a transfer
		inputSwapped, err := r.inputs(depth)
		if err != nil {
			return nil, false, err
		}
		m, multiAsset, err := r.outputs(recMaxOutputs)
		if err != nil {
			return nil, false, err
		}
		if idx, err := r.u8(); err != nil || idx >= m {
			return nil, false, errRecord
		}
		kn, err := r.take(64) // owner, owner nonce
		if err != nil {
			return nil, false, err
		}
		if err := r.skip(32 + 2); err != nil { // creator nonce, exit delay
			return nil, false, err
		}
		switch tag {
		case 3: // htlc-1: direction, payment hash, timeout, operator delay
			err = r.skip(1 + 32 + 4 + 2)
		case 5, 9: // landing: program, allowance
			err = r.skip(recProgramBytes + 8)
		case 10: // htlc-2: payment hash, timeout, refunder, refund delay
			err = r.skip(32 + 4 + 32 + 2)
		case 7: // enclave-1: holder, policy, a clawback flag and key
			if err = r.skip(64); err == nil {
				var f int
				if f, err = r.u8(); err == nil {
					switch f {
					case 0:
					case 1:
						err = r.skip(32)
					default:
						err = errRecord
					}
				}
			}
		}
		if err != nil {
			return nil, false, err
		}
		// An atomic trade pays both assets in one transfer.
		return &recLeaf{hex.EncodeToString(kn[:32]), hex.EncodeToString(kn[32:])}, multiAsset || inputSwapped, nil
	case 4: // a fill of an order
		if _, _, _, err := r.record(depth + 1); err != nil {
			return nil, false, err
		}
		if err := r.skip(64 + 1); err != nil { // signature, partial
			return nil, false, err
		}
		if _, err := r.inputs(depth); err != nil {
			return nil, false, err
		}
		m, _, err := r.outputs(recMaxFillOutputs)
		if err != nil || m < 2 {
			return nil, false, errRecord
		}
		if idx, err := r.u8(); err != nil || idx >= m {
			return nil, false, errRecord
		}
		kind, err := r.u8()
		if err != nil {
			return nil, false, err
		}
		switch kind {
		case 0, 1: // credited back to the maker, or the order's rest: a nonce, the maker's key
			n, err := r.take(32)
			if err != nil {
				return nil, false, err
			}
			return &recLeaf{Nonce: hex.EncodeToString(n)}, true, nil
		case 2: // the taker's new leaf
			kn, err := r.take(64)
			if err != nil {
				return nil, false, err
			}
			if err := r.skip(32 + 2); err != nil {
				return nil, false, err
			}
			return &recLeaf{hex.EncodeToString(kn[:32]), hex.EncodeToString(kn[32:])}, true, nil
		}
		return nil, false, errRecord
	}
	return nil, false, errRecord
}

// innerLeaf reads the owner and nonce of a batch leaf, a board or an
// accumulator slot from its own record, which begins the same way in all
// three (record.rs, board.rs and accumulator.rs `to_bytes`): version,
// template id, template version, owner key, owner nonce.
func innerLeaf(rec []byte) (*recLeaf, error) {
	if len(rec) < 3+64 {
		return nil, errRecord
	}
	return &recLeaf{hex.EncodeToString(rec[3:35]), hex.EncodeToString(rec[35:67])}, nil
}

// inputs reads a transfer's inputs: each a full record, its checkpoint
// value and four signatures, in version 2 an exit flag, and for an htlc-2
// coin how it is spent (a claim with its preimage, or a refund).
func (r *recReader) inputs(depth int) (bool, error) {
	n, err := r.u8()
	if err != nil {
		return false, err
	}
	if n == 0 || n > recMaxInputs {
		return false, errRecord
	}
	var swapped bool
	for i := 0; i < n; i++ {
		_, tag, inputSwapped, err := r.record(depth + 1)
		if err != nil {
			return false, err
		}
		swapped = swapped || inputSwapped
		if err := r.skip(8 + 4*64); err != nil {
			return false, err
		}
		if r.v2 {
			if f, err := r.u8(); err != nil || f > 1 {
				return false, errRecord
			}
		}
		if tag == 10 {
			switch f, err := r.u8(); {
			case err != nil:
				return false, err
			case f == 0:
				if err := r.skip(32); err != nil {
					return false, err
				}
			case f != 1:
				return false, errRecord
			}
		}
	}
	return swapped, nil
}

// outputs compares asset IDs of positive outputs within a single transfer or fill.
func (r *recReader) outputs(max int) (count int, multiAsset bool, err error) {
	count, err = r.u8()
	if err != nil || count == 0 || count > max {
		return 0, false, errRecord
	}
	var first []byte
	for i := 0; i < count; i++ {
		asset, err := r.take(32)
		if err != nil {
			return 0, false, err
		}
		amount, err := r.take(8)
		if err != nil {
			return 0, false, err
		}
		if binary.LittleEndian.Uint64(amount) > 0 {
			if first == nil {
				first = asset
			} else if !bytes.Equal(asset, first) {
				multiAsset = true
			}
		}
		n, err := r.compactSize()
		if err != nil || n > recMaxDestination {
			return 0, false, errRecord
		}
		if err := r.skip(int(n)); err != nil {
			return 0, false, err
		}
	}
	return count, multiAsset, nil
}
