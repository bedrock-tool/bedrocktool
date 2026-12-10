package connectinfo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bedrock-tool/bedrocktool/locale"
)

// HTTPAddressError suggests a plaintext address for the user to select explicitly.
type HTTPAddressError struct {
	Address string
	Cause   error
}

func (e *HTTPAddressError) Error() string {
	return locale.Loc("nethernet_http_address", locale.Strmap{"Address": e.Address})
}

func (e *HTTPAddressError) Unwrap() error { return e.Cause }

// SuggestHTTP checks the unauthenticated status endpoint after a failed HTTPS
// signaling request. Explicit schemes and unrelated dial failures are left alone.
func SuggestHTTP(ctx context.Context, input, address string, cause error) error {
	if strings.Contains(input, "://") || (!errors.Is(cause, io.EOF) &&
		!errors.Is(cause, io.ErrUnexpectedEOF) && !errors.Is(cause, http.ErrSchemeMismatch)) {
		return cause
	}
	var requestError *url.Error
	if !errors.As(cause, &requestError) || requestError.Op != "Post" {
		return cause
	}
	base, err := url.Parse(address)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" {
		return cause
	}
	statusURL := base.JoinPath("/v1/join")
	statusPath := "/" + strings.TrimPrefix(statusURL.Path, "/")
	failed, err := url.Parse(requestError.URL)
	if err != nil || failed.Scheme != base.Scheme || failed.Host != base.Host ||
		!strings.HasPrefix(failed.Path, statusPath+"/") {
		return cause
	}
	base.Scheme = "http"
	statusURL.Scheme = "http"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL.String(), nil)
	if err != nil {
		return cause
	}
	client := http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return cause
	}
	defer response.Body.Close()
	var status struct {
		Protocol int    `json:"protocol"`
		Version  string `json:"version"`
	}
	if response.StatusCode != http.StatusOK ||
		json.NewDecoder(io.LimitReader(response.Body, 16<<10)).Decode(&status) != nil ||
		status.Protocol <= 0 || status.Version == "" {
		return cause
	}
	return &HTTPAddressError{Address: base.String(), Cause: cause}
}
