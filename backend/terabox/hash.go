package terabox

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	gohash "hash"

	"github.com/rclone/rclone/fs/hash"
)

// blockSize is the block size of the md5 Terabox reports (D3).
const blockSize = 4 << 20

// TeraboxHash is the md5 Terabox reports for a file (D3): the content
// MD5 for files up to 4 MiB, above that the MD5 of the JSON list of the
// hex MD5s of each 4 MiB block.
var TeraboxHash hash.Type

func init() {
	TeraboxHash = hash.RegisterHash("terabox", "Terabox", 32, newBlockHasher)
}

// blockHasher computes TeraboxHash.
type blockHasher struct {
	cur    gohash.Hash // MD5 of the current block
	n      int         // bytes in the current block
	blocks []string    // hex MD5s of the finished blocks
}

func newBlockHasher() gohash.Hash {
	return &blockHasher{cur: md5.New()}
}

// Write implements io.Writer.
func (h *blockHasher) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		k := min(len(p), blockSize-h.n)
		_, _ = h.cur.Write(p[:k])
		h.n += k
		p = p[k:]
		if h.n == blockSize {
			h.blocks = append(h.blocks, hex.EncodeToString(h.cur.Sum(nil)))
			h.cur.Reset()
			h.n = 0
		}
	}
	return total, nil
}

// Sum appends the hash to b.
func (h *blockHasher) Sum(b []byte) []byte {
	blocks := h.blocks
	if h.n > 0 || len(blocks) == 0 {
		blocks = append(blocks[:len(blocks):len(blocks)], hex.EncodeToString(h.cur.Sum(nil)))
	}
	if len(blocks) == 1 {
		sum, _ := hex.DecodeString(blocks[0])
		return append(b, sum...)
	}
	j, _ := json.Marshal(blocks)
	sum := md5.Sum(j)
	return append(b, sum[:]...)
}

// Reset resets the hash.
func (h *blockHasher) Reset() {
	h.cur.Reset()
	h.n = 0
	h.blocks = nil
}

// Size is the size of the hash in bytes.
func (h *blockHasher) Size() int { return md5.Size }

// BlockSize is the block size of the underlying MD5.
func (h *blockHasher) BlockSize() int { return md5.BlockSize }
