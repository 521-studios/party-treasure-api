// Package ulid generates lexicographically-sortable unique identifiers: a 48-bit
// millisecond timestamp followed by 80 bits of crypto randomness, Crockford
// base32-encoded to 26 chars. Used for Item and LedgerEntry ids so a listing
// sorts by creation time. A tiny internal helper rather than a new dependency.
package ulid

import (
	"crypto/rand"
	"time"
)

// crockford is the ULID alphabet (Crockford base32: no I, L, O, U).
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// New returns a fresh 26-char ULID. It is time-ordered but NOT monotonic within
// a single millisecond — two ids minted in the same ms sort by their random
// tail, not insertion order.
// ponytail: no per-ms monotonic counter; add one only if intra-ms ordering ever matters.
func New() string {
	var b [16]byte
	ms := uint64(time.Now().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	_, _ = rand.Read(b[6:]) // crypto/rand never fails on Linux; ignore per stdlib norm
	return encode(b)
}

// encode maps the 16 bytes to 26 Crockford-base32 chars (the canonical ULID
// unrolled encoding — the first char carries the high 3 bits of byte 0).
func encode(id [16]byte) string {
	e := crockford
	d := make([]byte, 26)
	d[0] = e[(id[0]&224)>>5]
	d[1] = e[id[0]&31]
	d[2] = e[(id[1]&248)>>3]
	d[3] = e[((id[1]&7)<<2)|((id[2]&192)>>6)]
	d[4] = e[(id[2]&62)>>1]
	d[5] = e[((id[2]&1)<<4)|((id[3]&240)>>4)]
	d[6] = e[((id[3]&15)<<1)|((id[4]&128)>>7)]
	d[7] = e[(id[4]&124)>>2]
	d[8] = e[((id[4]&3)<<3)|((id[5]&224)>>5)]
	d[9] = e[id[5]&31]
	d[10] = e[(id[6]&248)>>3]
	d[11] = e[((id[6]&7)<<2)|((id[7]&192)>>6)]
	d[12] = e[(id[7]&62)>>1]
	d[13] = e[((id[7]&1)<<4)|((id[8]&240)>>4)]
	d[14] = e[((id[8]&15)<<1)|((id[9]&128)>>7)]
	d[15] = e[(id[9]&124)>>2]
	d[16] = e[((id[9]&3)<<3)|((id[10]&224)>>5)]
	d[17] = e[id[10]&31]
	d[18] = e[(id[11]&248)>>3]
	d[19] = e[((id[11]&7)<<2)|((id[12]&192)>>6)]
	d[20] = e[(id[12]&62)>>1]
	d[21] = e[((id[12]&1)<<4)|((id[13]&240)>>4)]
	d[22] = e[((id[13]&15)<<1)|((id[14]&128)>>7)]
	d[23] = e[(id[14]&124)>>2]
	d[24] = e[((id[14]&3)<<3)|((id[15]&224)>>5)]
	d[25] = e[id[15]&31]
	return string(d)
}
