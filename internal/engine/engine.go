// Package engine runs CCHP operations through embedded Restish v2.
//
// cchp owns the command tree, policy and output contract; Restish builds and
// sends the HTTP request from the pinned engine spec. The two meet only through
// Restish's supported embedding interfaces: a branded CLI with bundled config,
// a custom auth handler, a JSON content type that sends bodies byte for byte, a
// capture formatter, Restish's raw body output for downloads, and the process
// HTTP transport, which guards every request and records each response head.
package engine

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	restish "github.com/rest-sh/restish/v2"
	"github.com/rest-sh/restish/v2/config"

	"github.com/CCH-HQ/cchp-cli/internal/catalog"
)

const apiName = "cchp"

// Engine executes operations against one bound server.
type Engine struct {
	// BaseURL is the bound server, for example https://hub.example.com.
	BaseURL string
	// Token is the management token; empty for public operations and dry runs.
	Token string
	// StateDir holds the materialised engine spec and Restish's private config and cache.
	StateDir string
	// SpecGzip is the embedded engine spec.
	SpecGzip []byte
	// UserAgent is sent with every request.
	UserAgent string
}

// Request is one operation call.
type Request struct {
	Op *catalog.Operation
	// PathArgs holds path parameter values in path template order.
	PathArgs []string
	// Flags holds non-path parameters as flag/value pairs; array values repeat.
	Flags []Flag
	// Headers are extra "Name: value" request headers managed by cchp.
	Headers []string
	// JSONBody is sent byte for byte as the application/json body, or as the
	// named MultipartPayloadField part when FormFiles are also provided.
	JSONBody []byte
	// MultipartPayloadField names the text field carrying JSONBody when
	// sending a mixed multipart/form-data request alongside FormFiles.
	MultipartPayloadField string
	// BinaryFile is sent as the raw request body.
	BinaryFile string
	// FormFiles maps multipart field names to local file paths.
	FormFiles map[string]string
	// Retry allows Restish's automatic retry of transient failures (reads only).
	Retry bool
	// HeaderTimeout bounds the wait for response headers.
	HeaderTimeout time.Duration
	// MaxBodyMiB raises the response size limit for downloads.
	MaxBodyMiB int
	// MaxEvents stops a stream after this many events.
	MaxEvents int
	// OnEvent receives stream events; returning an error stops the stream.
	OnEvent func(Event) error
	// RawBody returns the response body byte for byte whatever its Content-Type,
	// server-sent events and NDJSON included; downloads use it.
	RawBody bool
	// DryRun builds the request without sending it.
	DryRun bool
}

// Flag is one parameter flag value.
type Flag struct {
	Name  string
	Value string
}

// Event is one server-sent event as Restish decoded it.
type Event struct {
	Payload any
}

// Result is the final HTTP response.
type Result struct {
	Status      int
	Header      http.Header
	Raw         []byte
	Body        any
	Diagnostics string
}

// PlannedRequest is what a dry run would have sent.
type PlannedRequest struct {
	Method string      `json:"method"`
	URL    string      `json:"url"`
	Header http.Header `json:"headers"`
	Body   []byte      `json:"-"`
}

// NotSentError reports a failure before any byte reached the server.
type NotSentError struct{ Err error }

func (e *NotSentError) Error() string { return e.Err.Error() }
func (e *NotSentError) Unwrap() error { return e.Err }

// UnknownOutcomeError reports a failure after the request may have reached the server.
type UnknownOutcomeError struct{ Err error }

func (e *UnknownOutcomeError) Error() string { return e.Err.Error() }
func (e *UnknownOutcomeError) Unwrap() error { return e.Err }

var (
	errDryRun   = errors.New("dry run: request not sent")
	errNoEngine = errors.New("the engine produced no response")
)

// One Restish run at a time: the transport guard below is process wide.
var runMu sync.Mutex

var guard = &transportGuard{}

func init() {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = guard.proxy
	http.DefaultTransport = &headTransport{base: base}
}

// headTransport is the process HTTP transport Restish sends through. It hands
// every request to the guarded standard library transport and records the head
// of each response of an engine run; the last one is the response Restish read.
type headTransport struct {
	base *http.Transport
}

func (t *headTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	guard.recordHead(resp)
	return resp, nil
}

// transportGuard sees every outgoing request, including redirect hops, through
// the Proxy hook of the process transport. During an engine run it refuses to
// carry credentials to any origin other than the bound one, captures dry runs,
// stops a run whose caller has given up from sending anything more, and keeps
// the head of the last response.
type transportGuard struct {
	mu      sync.Mutex
	origin  *url.URL
	dryRun  bool
	planned *PlannedRequest
	run     *runState
}

// runState belongs to one engine run. Fields are guarded by transportGuard.mu.
type runState struct {
	// sent is set once a request of this run has been let through to the network.
	sent bool
	// abandoned is set when the caller's deadline passed before anything was
	// sent; the guard then refuses every request of this run.
	abandoned bool
	// head is the status and headers of the last response of this run.
	head *responseHead
}

// responseHead is the status line and headers of one response.
type responseHead struct {
	status int
	header http.Header
}

func (g *transportGuard) recordHead(resp *http.Response) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.run != nil {
		g.run.head = &responseHead{status: resp.StatusCode, header: resp.Header.Clone()}
	}
}

func (g *transportGuard) arm(origin *url.URL, dryRun bool, run *runState) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.origin, g.dryRun, g.planned, g.run = origin, dryRun, nil, run
}

// abandon marks the run as given up. It returns false when a request of the
// run was already let through, so its outcome is unknown.
func (g *transportGuard) abandon(run *runState) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if run.sent {
		return false
	}
	run.abandoned = true
	return true
}

func (g *transportGuard) proxy(req *http.Request) (*url.URL, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	// Outside an engine run the process's other HTTP traffic passes unchanged.
	if g.run == nil {
		return http.ProxyFromEnvironment(req)
	}
	if g.run.abandoned {
		return nil, &NotSentError{Err: errors.New("the deadline passed before the request was sent")}
	}
	if g.dryRun {
		planned := &PlannedRequest{Method: req.Method, URL: req.URL.String(), Header: req.Header.Clone()}
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			data, err := io.ReadAll(body)
			if err != nil {
				return nil, err
			}
			planned.Body = data
		}
		g.planned = planned
		return nil, errDryRun
	}
	if req.Header.Get("Authorization") != "" && (g.origin == nil || !SameOrigin(g.origin, req.URL)) {
		return nil, &NotSentError{Err: fmt.Errorf("refusing to send credentials to %s; cchp only sends them to the signed-in server", originString(req.URL))}
	}
	g.run.sent = true
	return http.ProxyFromEnvironment(req)
}

// SameOrigin compares scheme, host and effective port.
func SameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) && effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func originString(u *url.URL) string { return u.Scheme + "://" + u.Host }

// authHandler attaches the management token, and only for the bound origin.
type authHandler struct {
	token  string
	origin *url.URL
	dryRun bool
}

func (a *authHandler) Parameters() []restish.AuthParam { return nil }

func (a *authHandler) Authenticate(_ context.Context, req *http.Request, _ restish.AuthContext) error {
	if !SameOrigin(a.origin, req.URL) {
		return &NotSentError{Err: fmt.Errorf("refusing to send credentials to %s; cchp only sends them to the signed-in server", originString(req.URL))}
	}
	if a.dryRun {
		req.Header.Set("Authorization", "Bearer [redacted]")
		return nil
	}
	if a.token == "" {
		return &NotSentError{Err: errors.New("not signed in")}
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	return nil
}

// captureFormatter receives the response from Restish instead of printing it.
// Bounded responses arrive through Format, stream events through FormatValue.
type captureFormatter struct {
	resp    *restish.Response
	onEvent func(Event) error
	events  int
}

func (f *captureFormatter) Format(_ io.Writer, resp *restish.Response, _ bool) error {
	f.resp = resp
	return nil
}

func (f *captureFormatter) FormatValue(_ io.Writer, value any, _ bool) error {
	f.events++
	if f.onEvent == nil {
		return nil
	}
	return f.onEvent(Event{Payload: value})
}

// rawJSON is the application/json content type: request bodies arrive as the
// exact JSON text cchp validated, so null, false, 0, "" and number spelling are
// sent unchanged, and responses decode numbers as json.Number.
func rawJSON() *restish.ContentType {
	return &restish.ContentType{
		Name:      "json",
		MIMETypes: []string{"application/json"},
		Suffixes:  []string{"+json"},
		Quality:   0.9,
		Marshal: func(v any) ([]byte, error) {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("engine: JSON bodies must arrive pre-encoded, got %T", v)
			}
			return []byte(s), nil
		},
		Unmarshal: DecodeJSON,
	}
}

// DecodeJSON decodes one JSON document keeping numbers as json.Number.
func DecodeJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("unexpected data after the JSON document")
	}
	return v, nil
}

// Plan returns the request a dry run would send.
func (e *Engine) Plan(ctx context.Context, req Request) (*PlannedRequest, error) {
	req.DryRun = true
	_, planned, err := e.run(ctx, req)
	return planned, err
}

// Do sends the request and returns the response.
func (e *Engine) Do(ctx context.Context, req Request) (*Result, error) {
	res, _, err := e.run(ctx, req)
	return res, err
}

func (e *Engine) run(ctx context.Context, req Request) (*Result, *PlannedRequest, error) {
	origin, err := url.Parse(e.BaseURL)
	if err != nil {
		return nil, nil, err
	}
	if req.MultipartPayloadField != "" && len(req.FormFiles) > 0 {
		return e.runMultipart(ctx, origin, req)
	}
	specPath, err := e.materialiseSpec()
	if err != nil {
		return nil, nil, err
	}
	args, stdin, cleanup, err := e.argv(req)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()

	type outcome struct {
		res     *Result
		planned *PlannedRequest
		sent    bool
		err     error
	}
	done := make(chan outcome, 1)
	state := &runState{}
	go func() {
		runMu.Lock()
		defer runMu.Unlock()
		guard.arm(origin, req.DryRun, state)
		capture := &captureFormatter{onEvent: req.OnEvent}
		cli := restish.New()
		cli.SetCommandName("cchp")
		cli.SetSignalHandling(false)
		cli.Paths = config.NewPathsWithConfigFile(filepath.Join(e.StateDir, "restish.json"))
		cli.AddAuthHandler("cchp", &authHandler{token: e.Token, origin: origin, dryRun: req.DryRun})
		cli.AddContentType(rawJSON())
		cli.AddFormatter("cchp", capture)
		auth := &restish.AuthConfig{Type: "cchp"}
		cli.SetDefaultConfig(&restish.Config{APIs: map[string]*restish.APIConfig{apiName: {
			BaseURL:   e.BaseURL,
			SpecFiles: []string{specPath},
			Profiles: map[string]*restish.ProfileConfig{"default": {
				Headers:     []string{"User-Agent: " + e.UserAgent},
				Auth:        auth,
				Credentials: map[string]*config.CredentialConfig{"managementBearer": {Auth: auth}},
			}},
		}}})
		cli.SetCommandSurface(restish.CommandSurface{PromotedAPI: apiName, HideSupportCommands: true})
		var stdout, stderr bytes.Buffer
		cli.Stdout, cli.Stderr, cli.Stdin = &stdout, &stderr, stdin
		runErr := cli.Run(args)

		guard.mu.Lock()
		planned, sent, head := guard.planned, state.sent, state.head
		guard.origin, guard.dryRun, guard.planned, guard.run = nil, false, nil, nil
		guard.mu.Unlock()
		if req.DryRun {
			if planned == nil {
				if runErr == nil {
					runErr = errNoEngine
				}
				done <- outcome{err: runErr}
				return
			}
			done <- outcome{planned: planned}
			return
		}
		if runErr != nil {
			done <- outcome{sent: sent, err: classify(runErr, sent, stderr.String())}
			return
		}
		var res *Result
		var err error
		if req.RawBody {
			res, err = rawResult(&stdout, head)
		} else {
			res, err = result(&stdout, capture)
		}
		if res != nil {
			res.Diagnostics = strings.TrimSpace(stderr.String())
		}
		done <- outcome{res: res, err: err}
	}()

	select {
	case out := <-done:
		return out.res, out.planned, out.err
	case <-ctx.Done():
		if guard.abandon(state) {
			return nil, nil, &NotSentError{Err: fmt.Errorf("deadline reached before the request was sent: %w", ctx.Err())}
		}
		return nil, nil, &UnknownOutcomeError{Err: fmt.Errorf("deadline reached before the server answered: %w", ctx.Err())}
	}
}

type openedFormFile struct {
	field       string
	filename    string
	contentType string
	file        *os.File
}

// runMultipart sends a mixed multipart/form-data request containing a JSON text
// payload field and one or more local binary file parts through the same
// guarded HTTP transport, same-origin auth and dry-run hook as Restish calls.
func (e *Engine) runMultipart(ctx context.Context, origin *url.URL, req Request) (*Result, *PlannedRequest, error) {
	if ctx.Err() != nil {
		return nil, nil, &NotSentError{Err: fmt.Errorf("deadline reached before the request was sent: %w", ctx.Err())}
	}
	targetURL, headerParams, err := buildDirectURL(origin, req)
	if err != nil {
		return nil, nil, &NotSentError{Err: err}
	}
	opened, err := openMultipartFiles(req.MultipartPayloadField, req.FormFiles)
	if err != nil {
		return nil, nil, &NotSentError{Err: err}
	}
	closeAll := func() {
		for _, f := range opened {
			if f.file != nil {
				_ = f.file.Close()
				f.file = nil
			}
		}
	}
	if req.DryRun {
		closeAll()
	}

	reqCtx := ctx
	var cancel context.CancelFunc
	if req.HeaderTimeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, req.HeaderTimeout)
		defer cancel()
	}

	var (
		body        io.Reader
		contentType string
		pr          *io.PipeReader
		writerDone  chan struct{}
	)
	if req.DryRun {
		contentType = "multipart/form-data; boundary=dry-run"
	} else {
		var pw *io.PipeWriter
		pr, pw = io.Pipe()
		mw := multipart.NewWriter(pw)
		contentType = mw.FormDataContentType()
		body = pr
		writerDone = make(chan struct{})
		go func() {
			defer close(writerDone)
			defer closeAll()
			writeErr := writeMultipartBody(mw, req.MultipartPayloadField, req.JSONBody, opened)
			if closeErr := mw.Close(); writeErr == nil {
				writeErr = closeErr
			}
			_ = pw.CloseWithError(writeErr)
		}()
	}

	httpReq, err := http.NewRequestWithContext(reqCtx, req.Op.Method, targetURL.String(), body)
	if err != nil {
		if pr != nil {
			_ = pr.Close()
			<-writerDone
		} else {
			closeAll()
		}
		return nil, nil, &NotSentError{Err: err}
	}
	httpReq.Header.Set("Content-Type", contentType)
	httpReq.Header.Set("Accept", "application/json")
	if e.UserAgent != "" {
		httpReq.Header.Set("User-Agent", e.UserAgent)
	}
	for k, vals := range headerParams {
		for _, v := range vals {
			httpReq.Header.Add(k, v)
		}
	}
	for _, h := range req.Headers {
		if k, v, ok := strings.Cut(h, ":"); ok {
			httpReq.Header.Add(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}
	if !req.Op.Public {
		ah := &authHandler{token: e.Token, origin: origin, dryRun: req.DryRun}
		if err := ah.Authenticate(reqCtx, httpReq, restish.AuthContext{}); err != nil {
			if pr != nil {
				_ = pr.Close()
				<-writerDone
			} else {
				closeAll()
			}
			return nil, nil, err
		}
	}

	type outcome struct {
		res     *Result
		planned *PlannedRequest
		err     error
	}
	done := make(chan outcome, 1)
	state := &runState{}
	go func() {
		runMu.Lock()
		defer runMu.Unlock()
		guard.arm(origin, req.DryRun, state)
		client := &http.Client{
			Transport: http.DefaultTransport,
			CheckRedirect: func(r *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				if !SameOrigin(origin, r.URL) {
					r.Header.Del("Authorization")
				}
				return nil
			},
		}
		resp, doErr := client.Do(httpReq)
		if pr != nil {
			_ = pr.Close()
			<-writerDone
		}

		guard.mu.Lock()
		planned, sent := guard.planned, state.sent
		guard.origin, guard.dryRun, guard.planned, guard.run = nil, false, nil, nil
		guard.mu.Unlock()

		if req.DryRun {
			if planned == nil {
				if doErr == nil {
					doErr = errNoEngine
				}
				done <- outcome{err: doErr}
				return
			}
			planned.Body = append([]byte(nil), req.JSONBody...)
			done <- outcome{planned: planned}
			return
		}
		if doErr != nil {
			done <- outcome{err: classify(doErr, sent, "")}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		var reader io.Reader = resp.Body
		if req.MaxBodyMiB > 0 {
			reader = io.LimitReader(resp.Body, int64(req.MaxBodyMiB)<<20)
		}
		raw, readErr := io.ReadAll(reader)
		if readErr != nil {
			done <- outcome{err: classify(readErr, true, "")}
			return
		}
		res := &Result{Status: resp.StatusCode, Header: resp.Header.Clone(), Raw: raw}
		if len(bytes.TrimSpace(raw)) > 0 {
			ct := strings.ToLower(resp.Header.Get("Content-Type"))
			if strings.HasPrefix(ct, "application/json") || strings.Contains(ct, "+json") {
				if decoded, err := DecodeJSON(raw); err == nil {
					res.Body = decoded
				}
			}
		}
		done <- outcome{res: res}
	}()

	select {
	case out := <-done:
		return out.res, out.planned, out.err
	case <-ctx.Done():
		if guard.abandon(state) {
			return nil, nil, &NotSentError{Err: fmt.Errorf("deadline reached before the request was sent: %w", ctx.Err())}
		}
		return nil, nil, &UnknownOutcomeError{Err: fmt.Errorf("deadline reached before the server answered: %w", ctx.Err())}
	}
}

func buildDirectURL(origin *url.URL, req Request) (*url.URL, http.Header, error) {
	path := req.Op.Path
	pathIdx := 0
	for _, p := range req.Op.Params {
		if p.In != "path" {
			continue
		}
		if pathIdx >= len(req.PathArgs) {
			return nil, nil, fmt.Errorf("missing path parameter %q", p.Name)
		}
		path = strings.Replace(path, "{"+p.Name+"}", url.PathEscape(req.PathArgs[pathIdx]), 1)
		pathIdx++
	}
	u := *origin
	basePath := strings.TrimSuffix(origin.EscapedPath(), "/")
	u.RawPath = basePath + path
	unescaped, err := url.PathUnescape(u.RawPath)
	if err != nil {
		u.Path = strings.TrimSuffix(origin.Path, "/") + path
		u.RawPath = ""
	} else {
		u.Path = unescaped
	}

	byFlag := make(map[string]catalog.Param, len(req.Op.Params))
	for _, p := range req.Op.Params {
		byFlag[p.Flag] = p
	}
	q := u.Query()
	hdr := http.Header{}
	for _, f := range req.Flags {
		p, ok := byFlag[f.Name]
		if !ok {
			continue
		}
		switch p.In {
		case "query":
			q.Add(p.Name, f.Value)
		case "header":
			hdr.Add(p.Name, f.Value)
		}
	}
	u.RawQuery = q.Encode()
	return &u, hdr, nil
}

func openMultipartFiles(payloadField string, files map[string]string) ([]openedFormFile, error) {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	opened := make([]openedFormFile, 0, len(names))
	closeAll := func() {
		for _, f := range opened {
			_ = f.file.Close()
		}
	}
	for _, name := range names {
		if name == payloadField {
			closeAll()
			return nil, fmt.Errorf("file field %q conflicts with payload field", name)
		}
		path := files[name]
		f, err := os.Open(path)
		if err != nil {
			closeAll()
			return nil, err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			closeAll()
			return nil, err
		}
		if info.IsDir() {
			_ = f.Close()
			closeAll()
			return nil, fmt.Errorf("%s is a directory", path)
		}
		var head [512]byte
		n, rerr := f.Read(head[:])
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			_ = f.Close()
			closeAll()
			return nil, rerr
		}
		if _, serr := f.Seek(0, io.SeekStart); serr != nil {
			_ = f.Close()
			closeAll()
			return nil, serr
		}
		opened = append(opened, openedFormFile{
			field:       name,
			filename:    filepath.Base(path),
			contentType: detectPartContentType(path, head[:n]),
			file:        f,
		})
	}
	return opened, nil
}

func detectPartContentType(path string, head []byte) string {
	if len(head) > 0 {
		detected := http.DetectContentType(head)
		if detected != "application/octet-stream" && !strings.HasPrefix(detected, "text/plain") {
			return detected
		}
	}
	if ext := filepath.Ext(path); ext != "" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			return byExt
		}
	}
	return "application/octet-stream"
}

var quoteEscaper = strings.NewReplacer("\\", "\\\\", `"`, `\"`, "\r", "", "\n", "")

func writeMultipartBody(mw *multipart.Writer, payloadField string, payload []byte, files []openedFormFile) error {
	ph := make(textproto.MIMEHeader)
	ph.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"`, quoteEscaper.Replace(payloadField)))
	ph.Set("Content-Type", "application/json")
	pw, err := mw.CreatePart(ph)
	if err != nil {
		return err
	}
	if _, err := pw.Write(payload); err != nil {
		return err
	}
	for _, f := range files {
		fh := make(textproto.MIMEHeader)
		fh.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, quoteEscaper.Replace(f.field), quoteEscaper.Replace(f.filename)))
		fh.Set("Content-Type", f.contentType)
		fw, err := mw.CreatePart(fh)
		if err != nil {
			return err
		}
		if _, err := io.Copy(fw, f.file); err != nil {
			return err
		}
	}
	return nil
}

func classify(err error, sent bool, stderr string) error {
	if notSent, ok := errors.AsType[*NotSentError](err); ok {
		return notSent
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return &NotSentError{Err: err}
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return &NotSentError{Err: err}
	}
	if !sent {
		msg := err.Error()
		if s := strings.TrimSpace(stderr); s != "" {
			msg = msg + ": " + s
		}
		return &NotSentError{Err: errors.New(msg)}
	}
	return &UnknownOutcomeError{Err: err}
}

func result(stdout *bytes.Buffer, capture *captureFormatter) (*Result, error) {
	if stdout.Len() == 0 {
		return nil, errNoEngine
	}
	// Restish printed the response head (--rsh-print h); read it with net/http.
	head, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(stdout.Bytes())), nil)
	if err != nil {
		return nil, fmt.Errorf("engine: reading the response head: %w", err)
	}
	_ = head.Body.Close()
	res := &Result{Status: head.StatusCode, Header: head.Header}
	if capture.resp != nil {
		res.Status = capture.resp.Status
		res.Header = http.Header(capture.resp.Headers)
		res.Raw = capture.resp.Raw
		res.Body = capture.resp.Body
	}
	return res, nil
}

// rawResult builds the result of a raw body run: Restish wrote the response
// body to stdout byte for byte (content encodings decoded), and the transport
// recorded the head of the response it read. An error response with a JSON
// body is also decoded, as the problem cchp reports.
func rawResult(stdout *bytes.Buffer, head *responseHead) (*Result, error) {
	if head == nil {
		return nil, errNoEngine
	}
	res := &Result{Status: head.status, Header: head.header, Raw: bytes.Clone(stdout.Bytes())}
	if head.status >= http.StatusMultipleChoices && len(res.Raw) > 0 {
		if media, _, err := mime.ParseMediaType(head.header.Get("Content-Type")); err == nil && (media == "application/json" || strings.HasSuffix(media, "+json")) {
			if body, err := DecodeJSON(res.Raw); err == nil {
				res.Body = body
			}
		}
	}
	return res, nil
}

// materialiseSpec writes the embedded engine spec once per content hash so
// Restish can load and cache it like any local spec file. It also creates the
// engine's private, empty Restish config file: cchp passes it explicitly, which
// keeps user and project Restish configuration out of every request.
func (e *Engine) materialiseSpec() (string, error) {
	if err := os.MkdirAll(e.StateDir, 0o700); err != nil {
		return "", err
	}
	cfgPath := filepath.Join(e.StateDir, "restish.json")
	if _, err := os.Stat(cfgPath); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(cfgPath, []byte("{}\n"), 0o600); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	sum := sha256.Sum256(e.SpecGzip)
	path := filepath.Join(e.StateDir, "engine-spec-"+hex.EncodeToString(sum[:8])+".json")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(e.SpecGzip))
	if err != nil {
		return "", err
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(e.StateDir, ".engine-spec-*")
	if err != nil {
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return path, os.Rename(tmp.Name(), path)
}

func (e *Engine) argv(req Request) ([]string, io.Reader, func(), error) {
	cleanup := func() {}
	args := []string{"cchp", "--rsh-config", filepath.Join(e.StateDir, "restish.json"), req.Op.ID}
	if !req.RawBody {
		// The capture formatter receives the response; Restish prints its head.
		args = append(args, "-o", "cchp", "--rsh-print", "hb")
	}
	// Without an output format Restish writes the body to its non-terminal
	// stdout byte for byte, for every Content-Type.
	args = append(args, "--rsh-ignore-status-code", "--rsh-no-paginate", "--rsh-no-cache")
	if req.Retry && !req.DryRun {
		args = append(args, "--rsh-retry", "2")
	} else {
		args = append(args, "--rsh-retry", "0")
	}
	if req.HeaderTimeout > 0 {
		args = append(args, "--rsh-timeout", req.HeaderTimeout.String())
	}
	if req.MaxBodyMiB > 0 {
		args = append(args, "--rsh-max-body-size", strconv.Itoa(req.MaxBodyMiB))
	}
	if req.MaxEvents > 0 && !req.RawBody {
		args = append(args, "--rsh-max-items", strconv.Itoa(req.MaxEvents))
	}
	for _, h := range req.Headers {
		args = append(args, "--rsh-header", h)
	}
	for _, f := range req.Flags {
		args = append(args, "--"+f.Name+"="+f.Value)
	}
	var stdin io.Reader = strings.NewReader("")
	var bodyArgs []string
	switch {
	case req.JSONBody != nil:
		literal, err := json.Marshal(string(req.JSONBody))
		if err != nil {
			return nil, nil, cleanup, err
		}
		stdin = bytes.NewReader(literal)
	case req.BinaryFile != "":
		// Restish reads @file bodies itself; a private link with a neutral name keeps
		// the file's bytes opaque whatever its name or location.
		dir, err := os.MkdirTemp(e.StateDir, "upload-")
		if err != nil {
			return nil, nil, cleanup, err
		}
		cleanup = func() { _ = os.RemoveAll(dir) }
		abs, err := filepath.Abs(req.BinaryFile)
		if err != nil {
			return nil, nil, cleanup, err
		}
		link := filepath.Join(dir, "body.bin")
		if err := os.Symlink(abs, link); err != nil {
			return nil, nil, cleanup, err
		}
		bodyArgs = append(bodyArgs, "@"+link)
	case len(req.FormFiles) > 0:
		names := make([]string, 0, len(req.FormFiles))
		for name := range req.FormFiles {
			names = append(names, name)
		}
		sort.Strings(names)
		var parts []string
		for _, name := range names {
			abs, err := filepath.Abs(req.FormFiles[name])
			if err != nil {
				return nil, nil, cleanup, err
			}
			quoted, err := json.Marshal("@" + abs)
			if err != nil {
				return nil, nil, cleanup, err
			}
			parts = append(parts, name+": "+string(quoted))
		}
		bodyArgs = append(bodyArgs, strings.Join(parts, ", "))
	}
	args = append(args, "--")
	args = append(args, req.PathArgs...)
	args = append(args, bodyArgs...)
	return args, stdin, cleanup, nil
}

// Commands lists the operation commands Restish builds from the engine spec,
// with any warnings it printed. cchp-gen uses it to run the whole spec through
// the engine and report operations it cannot build as unsupported.
func Commands(stateDir string, specGzip []byte) ([]string, string, error) {
	e := &Engine{BaseURL: "https://cchp.invalid", StateDir: stateDir, SpecGzip: specGzip, UserAgent: "cchp-gen"}
	specPath, err := e.materialiseSpec()
	if err != nil {
		return nil, "", err
	}
	runMu.Lock()
	defer runMu.Unlock()
	cli := restish.New()
	cli.SetCommandName("cchp")
	cli.SetSignalHandling(false)
	cli.Paths = config.NewPathsWithConfigFile(filepath.Join(stateDir, "restish.json"))
	cli.SetDefaultConfig(&restish.Config{APIs: map[string]*restish.APIConfig{apiName: {BaseURL: e.BaseURL, SpecFiles: []string{specPath}}}})
	cli.SetCommandSurface(restish.CommandSurface{PromotedAPI: apiName, HideSupportCommands: true})
	var stdout, stderr bytes.Buffer
	cli.Stdout, cli.Stderr, cli.Stdin = &stdout, &stderr, strings.NewReader("")
	if err := cli.Run([]string{"cchp", "--rsh-config", filepath.Join(stateDir, "restish.json"), "__complete", ""}); err != nil {
		return nil, stderr.String(), err
	}
	var names []string
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		name, _, _ := strings.Cut(line, "\t")
		names = append(names, name)
	}
	return names, stderr.String(), nil
}
