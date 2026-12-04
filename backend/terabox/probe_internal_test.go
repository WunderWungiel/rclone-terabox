package terabox

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestScrapeJsToken(t *testing.T) {
	page := `<script>var a=1;</script><script>decodeURIComponent("function%20fn%28a%29%7Bwindow.jsToken%20%3D%20a%7D%3Bfn%28%22ABC123def%22%29")</script>`
	assert.Equal(t, "ABC123def", ScrapeJsToken(page))
	assert.Equal(t, "", ScrapeJsToken("<html>no token</html>"))
	assert.Equal(t, "", ScrapeJsToken("fn%28%22unterminated"))
}
