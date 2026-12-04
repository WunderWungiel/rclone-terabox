package terabox

import (
	"encoding/hex"
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/rclone/rclone/fs/hash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBlockHasher checks the terabox hash against the sums the probe
// recorded for the same deterministic content.
func TestBlockHasher(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "blockhash.json"))
	require.NoError(t, err)
	var golden struct {
		Files []struct {
			Size         int    `json:"size"`
			BlockListMD5 string `json:"blockListMD5"`
		} `json:"files"`
	}
	require.NoError(t, json.Unmarshal(b, &golden))
	require.NotEmpty(t, golden.Files)
	for _, g := range golden.Files {
		data := make([]byte, g.Size)
		_, _ = rand.New(rand.NewSource(1)).Read(data)

		h := newBlockHasher()
		// write in uneven pieces to cross block boundaries
		for rest := data; len(rest) > 0; {
			n := min(len(rest), 1000003)
			_, _ = h.Write(rest[:n])
			rest = rest[n:]
		}
		assert.Equal(t, g.BlockListMD5, hexSum(h), "size %d", g.Size)
	}
}

func TestBlockHasherRegistered(t *testing.T) {
	assert.Equal(t, "terabox", TeraboxHash.String())
	hs, err := hash.NewMultiHasherTypes(hash.NewHashSet(TeraboxHash))
	require.NoError(t, err)
	sums := hs.Sums()
	assert.Equal(t, "d41d8cd98f00b204e9800998ecf8427e", sums[TeraboxHash])
}

func hexSum(h interface{ Sum([]byte) []byte }) string {
	return hex.EncodeToString(h.Sum(nil))
}
