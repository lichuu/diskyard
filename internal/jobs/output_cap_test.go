package jobs

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestPingErrorHoldsNoAddress(t *testing.T) {
	err := withoutAddress(&url.Error{Op: "Post", URL: "https://hc.example/uuid-1234", Err: errors.New("refused")})
	if strings.Contains(err.Error(), "uuid-1234") {
		t.Error(err)
	}
}
