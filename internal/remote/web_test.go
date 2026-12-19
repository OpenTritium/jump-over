package remote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OpenTritium/jump-over/internal/model"
)

func TestKokoWebSocketURLPreservesEndpointPathAndQuery(t *testing.T) {
	cases := []struct {
		name     string
		base     string
		endpoint string
		want     string
	}{
		{
			name:     "terminal",
			base:     "http://192.0.2.10:50080",
			endpoint: "/koko/ws/terminal/?disableautohash=false&token=token-id",
			want:     "ws://192.0.2.10:50080/koko/ws/terminal/?disableautohash=false&token=token-id",
		},
		{
			name:     "elfinder with base path",
			base:     "https://example.test/jms/",
			endpoint: "/koko/ws/elfinder/?type=elfinder&target_id=asset&token=token-id",
			want:     "wss://example.test/jms/koko/ws/elfinder/?type=elfinder&target_id=asset&token=token-id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := kokoWebSocketURL(tc.base, tc.endpoint)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("kokoWebSocketURL(%q, %q) = %q, want %q", tc.base, tc.endpoint, got, tc.want)
			}
		})
	}
	if _, err := kokoWebSocketURL("http://example.test", "koko/ws/terminal/"); err == nil {
		t.Fatal("relative endpoint path must be rejected")
	}
}

func TestElFinderResponseAcceptsNumericFlagsAndAlias(t *testing.T) {
	payload := []byte(`{"api":2.105,"cwd":{"name":"Home","hash":"h","mime":"directory","size":20480,"ts":1797664694,"read":1,"write":1},"files":[{"name":"link","hash":"l","mime":"file","size":2,"ts":1797664694,"read":1,"write":0,"alias":"target.txt"}]}`)
	response, err := decodeResponse(payload)
	if err != nil {
		t.Fatalf("decode numeric elFinder flags: %v", err)
	}
	if response.CWD == nil || !bool(response.CWD.Read) || !bool(response.CWD.Write) {
		t.Fatalf("cwd flags not decoded: %+v", response.CWD)
	}
	if len(response.Files) != 1 || !bool(response.Files[0].Read) || bool(response.Files[0].Write) {
		t.Fatalf("file flags not decoded: %+v", response.Files)
	}
	info := (&webFiles{}).toFileInfo(response.Files[0], "/link")
	if info.LinkTarget != "target.txt" {
		t.Fatalf("alias not mapped to link_target: %+v", info)
	}
}

func TestDialKoKoReportsHTTPStatusWithoutFollowingRedirect(t *testing.T) {
	followedLogin := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/koko/ws/terminal/":
			http.Redirect(w, r, "/core/auth/login/?next=/koko/ws/terminal/", http.StatusFound)
		case "/core/auth/login/":
			followedLogin = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	conn := model.Connection{BaseURL: server.URL}
	_, err := dialKoKo(context.Background(), conn, strings.Replace(server.URL, "http", "ws", 1)+"/koko/ws/terminal/")
	requireErrorCode(t, err, "NATIVE_UNAVAILABLE", "HTTP 302", "101")
	if followedLogin {
		t.Fatal("websocket dial followed the login redirect and hid HTTP 302")
	}
}
