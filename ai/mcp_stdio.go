package ai

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/KomeiDiSanXian/remilia/v2/internal/jsonx"
)

const maxMCPStderrBytes = 4 << 10

// buildStdioEnv 构造子进程环境：仅继承 allowlist 中列出的父进程变量（nil 使用
// 默认安全白名单，非 nil 空切片表示不继承），再叠加显式 Env（覆盖同名项）。
// 输出按键排序以保证确定性；不经过任何 shell 展开。
func buildStdioEnv(allowlist []string, explicit map[string]string, parent []string) []string {
	if allowlist == nil {
		allowlist = defaultMCPEnvAllowlist()
	}
	allowed := make([]string, 0, len(allowlist))
	for _, key := range allowlist {
		key = strings.TrimSpace(key)
		if key != "" && !strings.ContainsAny(key, "=\x00") {
			allowed = append(allowed, key)
		}
	}
	env := make(map[string]string, len(explicit)+len(allowed))
	for _, entry := range parent {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		for _, want := range allowed {
			if envKeyEqual(key, want) {
				env[key] = value
				break
			}
		}
	}
	for key, value := range explicit {
		key = strings.TrimSpace(key)
		if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsAny(value, "\x00") {
			continue
		}
		// 在 Windows 上环境变量名大小写不敏感，显式项覆盖同名的继承项。
		for existing := range env {
			if existing != key && envKeyEqual(existing, key) {
				delete(env, existing)
			}
		}
		env[key] = value
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+env[key])
	}
	return out
}

func envKeyEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

type stdioWriteRequest struct {
	payload []byte
	done    chan error
}

type stdioTransport struct {
	client *MCPClient
	cfg    MCPConfig

	cmd      *exec.Cmd
	stdinW   *os.File
	stdoutR  *os.File
	stderrR  *os.File
	writeCh  chan stdioWriteRequest
	stopCh   chan struct{}
	closedCh chan struct{}

	closeStdinOnce sync.Once
	closeReadOnce  sync.Once
	stopWriterOnce sync.Once
	killOnce       sync.Once
	failOnce       sync.Once
	closeOnce      sync.Once

	mu        sync.Mutex
	pending   map[int64]chan mcpAsyncResult
	closedErr error
	closing   bool
	stderr    boundedStderr

	stdoutDone chan struct{}
	stderrDone chan struct{}
	wg         sync.WaitGroup
}

func newStdioTransport(cfg MCPConfig, client *MCPClient) *stdioTransport {
	return &stdioTransport{
		client:     client,
		cfg:        cfg,
		writeCh:    make(chan stdioWriteRequest, 32),
		stopCh:     make(chan struct{}),
		closedCh:   make(chan struct{}),
		pending:    make(map[int64]chan mcpAsyncResult),
		stdoutDone: make(chan struct{}),
		stderrDone: make(chan struct{}),
	}
}

func (t *stdioTransport) Start(ctx context.Context, c *MCPClient) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.cfg.Cwd != "" {
		info, err := os.Stat(t.cfg.Cwd)
		if err != nil {
			return fmt.Errorf("%w: stdio cwd: %w", ErrMCPTransport, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: stdio cwd is not a directory", ErrMCPTransport)
		}
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("%w: stdio stdin pipe: %w", ErrMCPTransport, err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return fmt.Errorf("%w: stdio stdout pipe: %w", ErrMCPTransport, err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return fmt.Errorf("%w: stdio stderr pipe: %w", ErrMCPTransport, err)
	}
	cleanup := func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
	}

	cmd := exec.Command(t.cfg.Command, t.cfg.Args...)
	cmd.Dir = t.cfg.Cwd
	cmd.Env = buildStdioEnv(t.cfg.EnvAllowlist, t.cfg.Env, os.Environ())
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	if err := cmd.Start(); err != nil {
		cleanup()
		return fmt.Errorf("%w: stdio start: %w", ErrMCPTransport, err)
	}
	// 父进程只保留管道自己的一端，避免等待 EOF 时被本进程写端阻塞。
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()

	t.mu.Lock()
	t.cmd = cmd
	t.stdinW = stdinW
	t.stdoutR = stdoutR
	t.stderrR = stderrR
	t.mu.Unlock()

	t.wg.Add(4)
	go t.writeLoop()
	go t.stdoutLoop(c)
	go t.stderrLoop()
	go t.waitLoop()
	return nil
}

func (t *stdioTransport) writeLoop() {
	defer t.wg.Done()
	for {
		select {
		case <-t.stopCh:
			return
		case req := <-t.writeCh:
			payload := make([]byte, 0, len(req.payload)+1)
			payload = append(payload, req.payload...)
			payload = append(payload, '\n')
			t.mu.Lock()
			stdin := t.stdinW
			t.mu.Unlock()
			var err error
			if stdin == nil {
				err = fmt.Errorf("%w: stdio stdin closed", ErrMCPTransport)
			} else {
				_, err = stdin.Write(payload)
			}
			if req.done != nil {
				select {
				case req.done <- err:
				default:
				}
			}
			if err != nil {
				t.signalFailure(fmt.Errorf("%w: stdio write: %w", ErrMCPTransport, err), true)
				return
			}
		}
	}
}

func (t *stdioTransport) stdoutLoop(c *MCPClient) {
	defer t.wg.Done()
	defer close(t.stdoutDone)
	defer func() {
		t.mu.Lock()
		stdout := t.stdoutR
		t.mu.Unlock()
		if stdout != nil {
			_ = stdout.Close()
		}
	}()
	t.mu.Lock()
	stdout := t.stdoutR
	t.mu.Unlock()
	if stdout == nil {
		return
	}
	scanner := bufio.NewScanner(stdout)
	maxLine := int(c.resourceLimits.maxResponseBytes)
	if maxLine <= 0 {
		maxLine = maxMCPResponseBytes
	}
	scanner.Buffer(make([]byte, 64*1024), maxLine)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg rpcResponse
		if err := jsonx.Unmarshal([]byte(line), &msg); err != nil {
			t.signalFailure(fmt.Errorf("%w: decode stdio message: %w", ErrMCPProtocol, err), true)
			return
		}
		if msg.Method != "" && msg.ID == 0 {
			c.dispatchNotification(msg.Method, msg.Params)
			continue
		}
		if msg.ID != 0 {
			t.mu.Lock()
			ch := t.pending[msg.ID]
			if ch != nil {
				delete(t.pending, msg.ID)
			}
			t.mu.Unlock()
			if ch != nil {
				if msg.Error != nil {
					ch <- mcpAsyncResult{err: msg.Error}
				} else {
					ch <- mcpAsyncResult{result: resultOrNull(msg.Result)}
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.signalFailure(fmt.Errorf("%w: stdio read: %w", ErrMCPProtocol, err), true)
		return
	}
	t.signalFailure(fmt.Errorf("%w: stdio stdout closed", ErrMCPTransport), true)
}

func (t *stdioTransport) stderrLoop() {
	defer t.wg.Done()
	defer close(t.stderrDone)
	defer func() {
		t.mu.Lock()
		stderr := t.stderrR
		t.mu.Unlock()
		if stderr != nil {
			_ = stderr.Close()
		}
	}()
	t.mu.Lock()
	stderr := t.stderrR
	t.mu.Unlock()
	if stderr == nil {
		return
	}
	_, _ = io.Copy(&t.stderr, stderr)
}

func (t *stdioTransport) waitLoop() {
	defer t.wg.Done()
	t.mu.Lock()
	cmd := t.cmd
	t.mu.Unlock()
	if cmd == nil {
		return
	}
	waitErr := cmd.Wait()
	<-t.stdoutDone
	<-t.stderrDone
	t.mu.Lock()
	closing := t.closing
	closedErr := t.closedErr
	t.mu.Unlock()
	if closing || closedErr != nil {
		return
	}
	detail := ""
	if stderr := strings.TrimSpace(t.stderr.String()); stderr != "" {
		if len(stderr) > 512 {
			stderr = stderr[len(stderr)-512:]
		}
		detail = ": " + stderr
	}
	if waitErr != nil {
		t.signalFailure(fmt.Errorf("%w: stdio child exited: %v%s", ErrMCPTransport, waitErr, detail), true)
		return
	}
	t.signalFailure(fmt.Errorf("%w: stdio child exited%s", ErrMCPTransport, detail), true)
}

func (t *stdioTransport) currentClosedError() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closedErr != nil {
		return t.closedErr
	}
	return fmt.Errorf("%w: stdio transport closed", ErrMCPTransport)
}

func (t *stdioTransport) signalFailure(err error, notify bool) {
	if err == nil {
		err = fmt.Errorf("%w: stdio transport failed", ErrMCPTransport)
	}
	first := false
	t.failOnce.Do(func() {
		first = true
		t.mu.Lock()
		t.closedErr = err
		t.mu.Unlock()
		close(t.closedCh)
	})
	t.closeStdin()
	t.stopWriterOnce.Do(func() { close(t.stopCh) })
	t.killOnce.Do(func() {
		t.mu.Lock()
		cmd := t.cmd
		t.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	if notify && first {
		t.mu.Lock()
		closing := t.closing
		t.mu.Unlock()
		if !closing {
			gen, _, _ := t.client.generationSnapshot()
			t.client.handleTransportClosed(gen, err)
		}
	}
}

func (t *stdioTransport) closeStdin() {
	t.closeStdinOnce.Do(func() {
		t.mu.Lock()
		stdin := t.stdinW
		t.mu.Unlock()
		if stdin != nil {
			_ = stdin.Close()
		}
	})
}

func (t *stdioTransport) closeReadEnds() {
	t.closeReadOnce.Do(func() {
		t.mu.Lock()
		stdout, stderr := t.stdoutR, t.stderrR
		t.mu.Unlock()
		if stdout != nil {
			_ = stdout.Close()
		}
		if stderr != nil {
			_ = stderr.Close()
		}
	})
}

func (t *stdioTransport) enqueue(ctx context.Context, payload []byte) error {
	done := make(chan error, 1)
	req := stdioWriteRequest{payload: payload, done: done}
	select {
	case <-t.closedCh:
		return t.currentClosedError()
	case <-ctx.Done():
		return ctx.Err()
	case t.writeCh <- req:
	}
	select {
	case err := <-done:
		return err
	case <-t.closedCh:
		select {
		case err := <-done:
			return err
		default:
		}
		return t.currentClosedError()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *stdioTransport) RoundTrip(ctx context.Context, req rpcRequest, payload []byte, wantResponse bool) (jsonx.RawMessage, error) {
	var pendingCh chan mcpAsyncResult
	if wantResponse {
		pendingCh = make(chan mcpAsyncResult, 1)
		t.mu.Lock()
		select {
		case <-t.closedCh:
			t.mu.Unlock()
			return nil, t.currentClosedErrorLocked()
		default:
		}
		if t.closedErr != nil {
			err := t.closedErr
			t.mu.Unlock()
			return nil, err
		}
		t.pending[req.ID] = pendingCh
		t.mu.Unlock()
		defer func() {
			t.mu.Lock()
			if current, ok := t.pending[req.ID]; ok && current == pendingCh {
				delete(t.pending, req.ID)
			}
			t.mu.Unlock()
		}()
	}
	if err := t.enqueue(ctx, payload); err != nil {
		return nil, err
	}
	if !wantResponse {
		return nil, nil
	}
	select {
	case result := <-pendingCh:
		if result.err != nil {
			return nil, result.err
		}
		return result.result, nil
	case <-t.closedCh:
		select {
		case result := <-pendingCh:
			if result.err != nil {
				return nil, result.err
			}
			return result.result, nil
		default:
			return nil, t.currentClosedError()
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *stdioTransport) currentClosedErrorLocked() error {
	if t.closedErr != nil {
		return t.closedErr
	}
	return fmt.Errorf("%w: stdio transport closed", ErrMCPTransport)
}

func (t *stdioTransport) Close() error {
	if t == nil {
		return nil
	}
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closing = true
		started := t.cmd != nil
		t.mu.Unlock()
		if !started {
			return
		}
		t.signalFailure(fmt.Errorf("%w: stdio transport closed", ErrMCPTransport), false)
		t.closeStdin()
		t.stopWriterOnce.Do(func() { close(t.stopCh) })
		t.killOnce.Do(func() {
			t.mu.Lock()
			cmd := t.cmd
			t.mu.Unlock()
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		})
		t.closeReadEnds()
		t.wg.Wait()
	})
	return nil
}

// boundedStderr 只保留最后 maxMCPStderrBytes 字节，避免异常子进程无限输出占满内存。
type boundedStderr struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *boundedStderr) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Write(p)
	if b.buf.Len() > maxMCPStderrBytes {
		raw := b.buf.Bytes()
		kept := append([]byte(nil), raw[len(raw)-maxMCPStderrBytes:]...)
		b.buf.Reset()
		_, _ = b.buf.Write(kept)
	}
	return len(p), nil
}

func (b *boundedStderr) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// 编译期断言：确保内部错误类型实现 error。
var _ error = (*mcpCallTimeoutError)(nil)
var _ error = (*mcpTransportError)(nil)
var _ error = (*mcpRedactedError)(nil)
