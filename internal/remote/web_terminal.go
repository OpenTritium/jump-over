package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/OpenTritium/jump-over/internal/model"
)

const (
	transportLabelWeb  = "web"
	kokoSubprotocol    = "JMS-KOKO"
	kokoHeartbeatEvery = 20 * time.Second
	kokoDialTimeout    = 30 * time.Second
	kokoConnectTimeout = 30 * time.Second
	kokoRequestTimeout = 60 * time.Second
)

// kokoFrame is one KoKo control or data frame.
type kokoFrame struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data string `json:"data"`
}

// koKoConnection bundles the websocket, cookie client, and token bookkeeping.
type koKoConnection struct {
	ws          *websocket.Conn
	conn        model.Connection
	closeOne    sync.Once
	closed      chan struct{}
	done        context.Context
	cancel      context.CancelFunc
	writeMu     sync.Mutex
	expireToken func(model.Connection)
}

// dialKoKo opens the KoKo websocket with cookies, origin, and subprotocol.
func dialKoKo(ctx context.Context, conn model.Connection, rawURL string) (*websocket.Conn, error) {
	header := http.Header{}
	if cookies := cookieHeader(conn.Cookies); cookies != "" {
		header.Set("Cookie", cookies)
	}
	if conn.BaseURL != "" {
		header.Set("Origin", conn.BaseURL)
	}
	dialCtx, cancel := context.WithTimeout(context.Background(), kokoDialTimeout)
	defer cancel()
	ws, response, err := websocket.Dial(dialCtx, rawURL, &websocket.DialOptions{
		HTTPHeader:   header,
		Subprotocols: []string{kokoSubprotocol},
		HTTPClient: &http.Client{
			Timeout: 0,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		if response != nil {
			return nil, model.Errorf("NATIVE_UNAVAILABLE", "open KoKo websocket: server returned HTTP %d instead of WebSocket 101; check the KoKo endpoint/version and login session", response.StatusCode)
		}
		return nil, model.Errorf("NATIVE_UNAVAILABLE", "open KoKo websocket: %s", err)
	}
	return ws, nil
}

// openKoKoSession requests a fresh connection token, dials the KoKo websocket
// and waits for the CONNECT frame that establishes the session id.
func (f *Factory) openKoKoSession(ctx context.Context, target model.Target, protocol, method, missingToken string, endpoint func(model.Connection) string) (*koKoConnection, string, error) {
	conn, err := f.gateway.Connection(ctx, target, protocol, method)
	if err != nil {
		return nil, "", err
	}
	if conn.TokenID == "" {
		f.expireToken(conn)
		return nil, "", model.Errorf("AUTH_REQUIRED", "%s", missingToken)
	}
	if conn.BaseURL == "" {
		f.expireToken(conn)
		return nil, "", model.Errorf("INVALID_ARGUMENT", "gateway returned no base URL for KoKo")
	}
	rawURL, err := kokoWebSocketURL(conn.BaseURL, endpoint(conn))
	if err != nil {
		f.expireToken(conn)
		return nil, "", err
	}
	ws, err := dialKoKo(ctx, conn, rawURL)
	if err != nil {
		f.expireToken(conn)
		return nil, "", err
	}
	done, cancel := context.WithCancel(context.Background())
	connection := &koKoConnection{ws: ws, conn: conn, closed: make(chan struct{}), done: done, cancel: cancel, expireToken: f.expireToken}
	frame, err := readKoKoFrame(ctx, ws, kokoConnectTimeout)
	if err != nil {
		connection.expire()
		return nil, "", fmt.Errorf("await KoKo CONNECT: %w", err)
	}
	if frame.Type != "CONNECT" || frame.ID == "" {
		connection.expire()
		return nil, "", model.Errorf("NATIVE_UNAVAILABLE", "KoKo CONNECT frame invalid")
	}
	return connection, frame.ID, nil
}

func (k *koKoConnection) send(ctx context.Context, frame kokoFrame) error {
	payload, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	return k.ws.Write(ctx, websocket.MessageText, payload)
}

// expire closes the websocket and expires the connection token; 404 is fine.
func (k *koKoConnection) expire() {
	k.closeOne.Do(func() {
		close(k.closed)
		k.cancel()
		_ = k.ws.Close(websocket.StatusNormalClosure, "")
		k.expireToken(k.conn)
	})
}

// webTerminal is a persistent KoKo web terminal channel.
type webTerminal struct {
	connection *koKoConnection
	terminalID string
	done       chan struct{}
	mu         sync.Mutex
	output     *io.PipeReader
	sink       *io.PipeWriter
	closed     bool
	readerDone sync.Once
}

// openWebTerminal connects to the KoKo terminal websocket, completes CONNECT,
// and sends TERMINAL_INIT. KoKo is a connection-establishment fallback only;
// the caller's context is not retained afterwards.
func (f *Factory) openWebTerminal(ctx context.Context, target model.Target, columns, rows int) (model.Terminal, error) {
	connection, terminalID, err := f.openKoKoSession(ctx, target, "ssh", "web_cli", "gateway returned no KoKo terminal token", func(conn model.Connection) string {
		return "/koko/ws/terminal/?disableautohash=false&token=" + url.QueryEscape(conn.TokenID)
	})
	if err != nil {
		return nil, err
	}
	output, sink := io.Pipe()
	terminal := &webTerminal{connection: connection, terminalID: terminalID, done: make(chan struct{}), output: output, sink: sink}
	initPayload := fmt.Sprintf(`{"cols":%d,"rows":%d,"code":""}`, columns, rows)
	initCtx, cancelInit := context.WithTimeout(context.Background(), kokoRequestTimeout)
	err = connection.send(initCtx, kokoFrame{ID: terminalID, Type: "TERMINAL_INIT", Data: initPayload})
	cancelInit()
	if err != nil {
		connection.expire()
		return nil, fmt.Errorf("initialize KoKo terminal: %w", err)
	}
	go terminal.readLoop()
	go terminal.heartbeatLoop()
	return terminal, nil
}

// readKoKoFrame waits for one text frame, ignoring binary output frames.
func readKoKoFrame(ctx context.Context, ws *websocket.Conn, limit time.Duration) (kokoFrame, error) {
	deadline := time.Now().Add(limit)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return kokoFrame{}, errors.New("timed out waiting for KoKo control frame")
		}
		readCtx, cancel := context.WithTimeout(ctx, remaining)
		kind, payload, err := ws.Read(readCtx)
		cancel()
		if err != nil {
			return kokoFrame{}, err
		}
		if kind != websocket.MessageText {
			continue
		}
		frame, parseErr := parseKoKoFrame(payload)
		if parseErr != nil {
			continue
		}
		if frame.Type == "CLOSE" || frame.Type == "ERROR" || frame.Type == "TERMINAL_ERROR" {
			detail := frame.Data
			if detail == "" {
				detail = frame.Type
			}
			return frame, fmt.Errorf("KoKo session closed: %s", detail)
		}
		return frame, nil
	}
}

// parseKoKoFrame decodes a KoKo JSON frame.
func parseKoKoFrame(payload []byte) (kokoFrame, error) {
	var frame kokoFrame
	if err := json.Unmarshal(payload, &frame); err != nil {
		return kokoFrame{}, err
	}
	return frame, nil
}

// readLoop pumps output frames into the read buffer until the socket dies.
func (t *webTerminal) readLoop() {
	defer t.readerDone.Do(func() {
		_ = t.sink.Close()
		close(t.done)
	})
	for {
		select {
		case <-t.connection.closed:
			return
		default:
		}
		kind, payload, err := t.connection.ws.Read(t.connection.done)
		if err != nil {
			return
		}
		if kind != websocket.MessageText {
			// Binary frames carry raw terminal output bytes.
			if !t.enqueue(payload) {
				return
			}
			continue
		}
		frame, parseErr := parseKoKoFrame(payload)
		if parseErr != nil {
			continue
		}
		switch frame.Type {
		case "TERMINAL_DATA":
			if !t.enqueue([]byte(frame.Data)) {
				return
			}
		case "TERMINAL_SESSION":
			continue
		case "CLOSE", "ERROR", "TERMINAL_ERROR":
			if frame.Data != "" {
				if !t.enqueue([]byte("\n" + frame.Data + "\n")) {
					return
				}
			}
			return
		}
	}
}

// heartbeatLoop keeps the KoKo session alive while the terminal is open.
func (t *webTerminal) heartbeatLoop() {
	ticker := time.NewTicker(kokoHeartbeatEvery)
	defer ticker.Stop()
	for {
		select {
		case <-t.connection.closed:
			return
		case <-t.done:
			return
		case <-ticker.C:
			if err := t.connection.send(t.connection.done, kokoFrame{ID: t.terminalID, Type: "PING", Data: ""}); err != nil {
				return
			}
		}
	}
}

func (t *webTerminal) enqueue(data []byte) bool {
	_, err := t.sink.Write(data)
	return err == nil
}

// Read returns raw output and surfaces remote closure as EOF.
func (t *webTerminal) Read(data []byte) (int, error) {
	count, err := t.output.Read(data)
	if errors.Is(err, io.ErrClosedPipe) {
		err = io.EOF
	}
	return count, err
}

// Write sends terminal data to the remote shell.
func (t *webTerminal) Write(p []byte) (int, error) {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return 0, errors.New("web terminal closed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), nativeWriteTimeout)
	defer cancel()
	if err := t.connection.send(ctx, kokoFrame{ID: t.terminalID, Type: "TERMINAL_DATA", Data: string(p)}); err != nil {
		return 0, fmt.Errorf("write KoKo terminal data: %w", err)
	}
	return len(p), nil
}

// Resize forwards the new dimensions to the KoKo terminal.
func (t *webTerminal) Resize(columns, rows int) error {
	if err := model.ValidateDimensions(columns, rows); err != nil {
		return err
	}
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return errors.New("web terminal closed")
	}
	payload := fmt.Sprintf(`{"cols":%d,"rows":%d}`, columns, rows)
	ctx, cancel := context.WithTimeout(context.Background(), kokoRequestTimeout)
	defer cancel()
	if err := t.connection.send(ctx, kokoFrame{ID: t.terminalID, Type: "TERMINAL_RESIZE", Data: payload}); err != nil {
		return fmt.Errorf("resize KoKo terminal: %w", err)
	}
	return nil
}

// Transport identifies the fallback channel.
func (t *webTerminal) Transport() string { return transportLabelWeb }

// Close terminates the websocket and expires the connection token.
func (t *webTerminal) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	t.mu.Unlock()
	_ = t.output.Close()
	_ = t.sink.Close()
	t.connection.expire()
	return nil
}
