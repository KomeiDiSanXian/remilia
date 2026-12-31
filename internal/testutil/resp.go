package testutil

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// RESPError 编码为 RESP 简单错误（"-..."）。
type RESPError string

// RESPSimple 编码为 RESP 简单字符串（"+..."）。
type RESPSimple string

// RESPArray 编码为 RESP 数组，元素可为 string/[]byte/int/int64/RESPArray/
// RESPError/RESPSimple 或 nil（编码为 null bulk）。
type RESPArray []any

// RESPServer 是最小 RESP2 假服务端，用于在没有 Redis daemon 的环境中确定性
// 验证客户端命令流与脚本参数（#889）。handler 接收客户端命令（包含命令名），
// 返回上述响应类型之一；并发连接共享 handler，由调用方自行加锁。
type RESPServer struct {
	ln     net.Listener
	handle func(args []string) any

	mu       sync.Mutex
	closed   bool
	conns    map[net.Conn]struct{}
	done     chan struct{}
	handlers sync.WaitGroup
}

// StartRESPServer 启动监听 127.0.0.1:0 的假 Redis 服务端，并在测试结束时关闭。
func StartRESPServer(t testing.TB, handle func(args []string) any) *RESPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("testutil: listen RESP server: %v", err)
	}
	s := &RESPServer{
		ln:     ln,
		handle: handle,
		conns:  make(map[net.Conn]struct{}),
		done:   make(chan struct{}),
	}
	go s.serve()
	t.Cleanup(s.Close)
	return s
}

// Addr 返回监听地址。
func (s *RESPServer) Addr() string { return s.ln.Addr().String() }

// Close 关闭监听与所有活动连接，并等待连接处理 goroutine 退出。
func (s *RESPServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	_ = s.ln.Close()
	for conn := range s.conns {
		_ = conn.Close()
	}
	s.mu.Unlock()
	<-s.done
	s.handlers.Wait()
}

func (s *RESPServer) serve() {
	defer close(s.done)
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			continue
		}
		s.conns[conn] = struct{}{}
		s.handlers.Add(1)
		s.mu.Unlock()
		go s.serveConn(conn)
	}
}

func (s *RESPServer) serveConn(conn net.Conn) {
	defer s.handlers.Done()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		_ = conn.Close()
	}()
	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	for {
		args, err := readRESPCommand(reader)
		if err != nil {
			return
		}
		if err := writeRESP(writer, s.handle(args)); err != nil {
			return
		}
	}
}

func readRESPCommand(reader *bufio.Reader) ([]string, error) {
	header, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	header = strings.TrimSuffix(strings.TrimSuffix(header, "\n"), "\r")
	if !strings.HasPrefix(header, "*") {
		return nil, fmt.Errorf("unexpected RESP header %q", header)
	}
	count, err := strconv.Atoi(header[1:])
	if err != nil || count <= 0 {
		return nil, fmt.Errorf("invalid RESP array length %q", header)
	}
	args := make([]string, 0, count)
	for range count {
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if !strings.HasPrefix(line, "$") {
			return nil, fmt.Errorf("unexpected RESP bulk header %q", line)
		}
		size, err := strconv.Atoi(line[1:])
		if err != nil || size < 0 {
			return nil, fmt.Errorf("invalid RESP bulk length %q", line)
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(reader, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

func writeRESP(writer *bufio.Writer, value any) error {
	if err := writeRESPValue(writer, value); err != nil {
		return err
	}
	return writer.Flush()
}

func writeRESPValue(writer *bufio.Writer, value any) error {
	switch v := value.(type) {
	case nil:
		_, err := writer.WriteString("$-1\r\n")
		return err
	case RESPError:
		_, err := fmt.Fprintf(writer, "-%s\r\n", string(v))
		return err
	case RESPSimple:
		_, err := fmt.Fprintf(writer, "+%s\r\n", string(v))
		return err
	case string:
		if _, err := fmt.Fprintf(writer, "$%d\r\n", len(v)); err != nil {
			return err
		}
		if _, err := writer.WriteString(v); err != nil {
			return err
		}
		_, err := writer.WriteString("\r\n")
		return err
	case []byte:
		if _, err := fmt.Fprintf(writer, "$%d\r\n", len(v)); err != nil {
			return err
		}
		if _, err := writer.Write(v); err != nil {
			return err
		}
		_, err := writer.WriteString("\r\n")
		return err
	case int:
		_, err := fmt.Fprintf(writer, ":%d\r\n", v)
		return err
	case int64:
		_, err := fmt.Fprintf(writer, ":%d\r\n", v)
		return err
	case RESPArray:
		if _, err := fmt.Fprintf(writer, "*%d\r\n", len(v)); err != nil {
			return err
		}
		for _, item := range v {
			if err := writeRESPValue(writer, item); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported RESP value %T", value)
	}
}
