package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func assertAdapterError(t *testing.T, response map[string]any, id any, unknown bool, reason, advice string) {
	t.Helper()
	if response["jsonrpc"] != "2.0" || response["id"] != id {
		t.Fatalf("wrong error identity: %v", response)
	}
	failure, ok := response["error"].(map[string]any)
	if !ok || failure["code"] != float64(brokerUnavailableCode) {
		t.Fatalf("missing broker error: %v", response)
	}
	data, ok := failure["data"].(map[string]any)
	if !ok || data["outcome_unknown"] != unknown || data["request_replayed"] != false || data["reason"] != reason {
		t.Fatalf("wrong failure semantics: %v", response)
	}
	if !strings.Contains(failure["message"].(string), advice) {
		t.Fatalf("missing recovery instructions: %v", response)
	}
	if unknown && !strings.Contains(failure["message"].(string), "verify file state") {
		t.Fatalf("missing mutation warning: %v", response)
	}
}
func waitFailedAdapter(t *testing.T, client *adapterTestClient) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- client.cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("broker loss produced successful adapter exit")
		}
	case <-time.After(5 * time.Second):
		_ = client.cmd.Process.Kill()
		<-done
		t.Fatal("adapter did not exit after broker loss")
	}
	if !strings.Contains(client.errors.String(), "shared LSP broker unavailable") || !strings.Contains(client.errors.String(), "verify file state") || !strings.Contains(client.errors.String(), "Broker log:") {
		t.Fatalf("missing unconditional stderr diagnostics: %s", client.errors.String())
	}
	_ = client.input.Close()
	if raw, err := client.reader.ReadBytes('\n'); len(raw) != 0 || err == nil {
		t.Fatalf("duplicate or unsolicited MCP response after failure: %s %v", raw, err)
	}
}
func TestActiveAndIdleAdaptersSurviveBrokerKill(t *testing.T) {
	binary := buildBrokerBinary(t)
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("BROKER_FAKE_ROOT", root)
	t.Cleanup(func() { cleanupTestBroker(t, state) })
	clients := make([]*adapterTestClient, 3)
	for i := range clients {
		client, err := startTestAdapter(binary, root, state, "--request-timeout", "10s")
		if err != nil {
			t.Fatal(err)
		}
		clients[i] = client
		t.Cleanup(func() {
			if client.cmd.ProcessState == nil {
				_ = client.cmd.Process.Kill()
				_ = client.cmd.Wait()
			}
			_ = client.input.Close()
		})
		if err = client.initialize(); err != nil {
			t.Fatal(err)
		}
	}
	document := filepath.Join(root, "main.go")
	if err := os.WriteFile(document, []byte("initial-content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "stall"), []byte("yes"), 0600); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		response map[string]any
		err      error
	}
	hover := make(chan outcome, 1)
	go func() {
		response, err := clients[0].exchange(2, "tools/call", map[string]any{"name": "hover", "arguments": map[string]any{"filePath": document, "line": 1, "column": 1}})
		hover <- outcome{response, err}
	}()
	await(t, time.Second, func() bool { _, err := os.Stat(filepath.Join(root, "request-seen")); return err == nil }, "hover did not reach LSP")
	const mutationID = "rename-opaque-2"
	wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": mutationID, "method": "tools/call", "params": map[string]any{"name": "rename_symbol", "arguments": map[string]any{"filePath": document, "line": 1, "column": 1, "newName": "other"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = clients[1].input.Write(append(wire, '\n')); err != nil {
		t.Fatal(err)
	}
	await(t, time.Second, func() bool {
		response, err := clients[2].exchange(3, "tools/call", map[string]any{"name": "lsp_status", "arguments": map[string]any{}})
		if err != nil {
			return false
		}
		result := response["result"].(map[string]any)
		text := result["content"].([]any)[0].(map[string]any)["text"].(string)
		var status struct {
			Queued int `json:"queued_tools"`
		}
		return json.Unmarshal([]byte(text), &status) == nil && status.Queued == 1
	}, "mutation never entered broker queue")
	descriptors, _ := filepath.Glob(filepath.Join(state, "*.json"))
	if len(descriptors) != 1 {
		t.Fatalf("expected one broker descriptor: %v", descriptors)
	}
	data, err := os.ReadFile(descriptors[0])
	if err != nil {
		t.Fatal(err)
	}
	var endpoint brokerEndpoint
	if err = json.Unmarshal(data, &endpoint); err != nil {
		t.Fatal(err)
	}
	process, err := os.FindProcess(endpoint.PID)
	if err != nil {
		t.Fatal(err)
	}
	if err = process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-hover:
		if result.err != nil {
			t.Fatal(result.err)
		}
		assertAdapterError(t, result.response, float64(2), true, "connection_lost", reconnectAdvice)
	case <-time.After(5 * time.Second):
		t.Fatal("active request got no broker-loss error")
	}
	line, err := clients[1].reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var response map[string]any
	if err = json.Unmarshal(line, &response); err != nil {
		t.Fatal(err)
	}
	assertAdapterError(t, response, mutationID, true, "connection_lost", reconnectAdvice)
	// Every adapter, active or idle, goes on with one replacement broker and LSP.
	if err = os.Remove(filepath.Join(root, "stall")); err != nil {
		t.Fatal(err)
	}
	for _, client := range clients {
		response, err := client.exchange(4, "tools/call", map[string]any{"name": "hover", "arguments": map[string]any{"filePath": document, "line": 1, "column": 1}})
		if err != nil || !strings.Contains(responseText(response), "initial-content") {
			t.Fatalf("adapter did not survive the broker loss: %v %v\n%s", response, err, client.errors.String())
		}
	}
	if pids := startedPIDs(root); len(pids) != 2 {
		t.Fatalf("expected one replacement LSP: %v", pids)
	}
	if _, err = os.Stat(filepath.Join(root, "renames")); !os.IsNotExist(err) {
		t.Fatal("interrupted mutation was replayed")
	}
	for _, client := range clients {
		client.close(t)
	}
}

func TestAdapterStartupFailureRepliesToInitialize(t *testing.T) {
	binary := buildBrokerBinary(t)
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("BROKER_FAKE_ROOT", root)
	t.Setenv("LOG_LEVEL", "FATAL") // stderr diagnosis must survive log filtering.
	t.Cleanup(func() { cleanupTestBroker(t, state) })
	if err := os.WriteFile(filepath.Join(root, "stall-init"), []byte("yes"), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := startTestAdapter(binary, root, state, "--init-timeout", "100ms", "--lock-timeout", "100ms")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if client.cmd.ProcessState == nil {
			_ = client.cmd.Process.Kill()
			_ = client.cmd.Wait()
		}
		_ = client.input.Close()
	})
	response, err := client.exchange(1, "initialize", map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "test", "version": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	assertAdapterError(t, response, float64(1), false, "startup_failed", restartAdvice)
	waitFailedAdapter(t, client)
}

// startFakeBrokerAdapter runs an adapter in this process. Each connection is
// served by the next handler and closed when that returns. The held owner lock
// keeps the adapter from spawning a real broker.
func startFakeBrokerAdapter(t *testing.T, handlers ...func(net.Conn, *bufio.Reader)) *fakeBrokerClient {
	t.Helper()
	dir, key := t.TempDir(), "fake"
	owner, err := tryOwnerLock(filepath.Join(dir, key+".lock"))
	if err != nil || owner == nil {
		t.Fatalf("lock: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(brokerEndpoint{Protocol: brokerProtocol, Key: key, PID: 12345, Address: listener.Addr().String(), Token: strings.Repeat("a", 64)})
	if err = os.WriteFile(filepath.Join(dir, key+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	client := &fakeBrokerClient{t: t, done: make(chan error, 1)}
	served := make(chan struct{})
	go func() {
		defer close(served)
		defer func() { _ = listener.Close() }()
		for _, handler := range handlers {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			reader := bufio.NewReader(conn)
			if _, err = reader.ReadString('\n'); err == nil {
				_, _ = fmt.Fprint(conn, "OK\n")
				handler(conn, reader)
			}
			_ = conn.Close()
		}
	}()
	input, hostInput := io.Pipe()
	hostOutput, output := io.Pipe()
	client.input, client.reader = hostInput, bufio.NewReader(hostOutput)
	go func() {
		client.done <- runAdapter(context.Background(), &config{lockTimeout: time.Second, initTimeout: time.Second}, dir, key, input, output)
	}()
	t.Cleanup(func() {
		_ = hostInput.Close()
		_ = hostOutput.Close()
		_ = listener.Close()
		<-served
		_ = owner.Close()
	})
	return client
}

type fakeBrokerClient struct {
	t      *testing.T
	input  io.WriteCloser
	reader *bufio.Reader
	done   chan error
}

func (c *fakeBrokerClient) send(raw string) {
	c.t.Helper()
	if _, err := fmt.Fprintln(c.input, raw); err != nil {
		c.t.Fatal(err)
	}
}
func (c *fakeBrokerClient) receive() map[string]any {
	c.t.Helper()
	line, err := c.reader.ReadBytes('\n')
	if err != nil {
		c.t.Fatal(err)
	}
	var response map[string]any
	if err = json.Unmarshal(line, &response); err != nil {
		c.t.Fatalf("partial broker frame corrupted MCP output: %s %v", line, err)
	}
	return response
}

// finish ends the client session and requires that nothing more was sent to it.
func (c *fakeBrokerClient) finish() {
	c.t.Helper()
	_ = c.input.Close()
	if raw, err := c.reader.ReadBytes('\n'); len(raw) != 0 || !errors.Is(err, io.EOF) {
		c.t.Fatalf("unexpected trailing output: %s %v", raw, err)
	}
	if err := <-c.done; err != nil {
		c.t.Fatal(err)
	}
}

const testInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"original"}}}`
const testInitialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}`

// expectFrame is for broker goroutines, which must not call t.Fatal.
func expectFrame(t *testing.T, reader *bufio.Reader, want string) {
	if line, err := reader.ReadString('\n'); err != nil || strings.TrimSpace(line) != want {
		t.Errorf("broker received %q %v, want %s", line, err, want)
	}
}
func answer(conn net.Conn, id string) {
	_, _ = fmt.Fprintln(conn, `{"jsonrpc":"2.0","id":`+id+`,"result":{}}`)
}

func TestAdapterRejectsTruncatedBrokerFrameWithoutDuplicatingCompletedRequests(t *testing.T) {
	client := startFakeBrokerAdapter(t, func(conn net.Conn, reader *bufio.Reader) {
		_, _ = reader.ReadString('\n')
		answer(conn, "1") // Normalize 1.0 to 1 as the real MCP server does.
		_, _ = reader.ReadString('\n')
		_, _ = reader.ReadString('\n')
		_, _ = fmt.Fprint(conn, `{"jsonrpc":"2.0","id":2,"result":`)
	}, func(conn net.Conn, reader *bufio.Reader) {
		expectFrame(t, reader, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
		answer(conn, "3")
		_, _ = reader.ReadString('\n')
	})
	client.send(`{"jsonrpc":"2.0","id":1.0,"method":"ping"}`)
	if response := client.receive(); response["id"] != float64(1) || response["result"] == nil {
		t.Fatalf("completed response lost: %v", response)
	}
	client.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	client.send(`{"jsonrpc":"2.0","id":"opaque","method":"ping"}`)
	ids := map[any]bool{float64(2): false, "opaque": false}
	for range ids {
		response := client.receive()
		id := response["id"]
		if seen, exists := ids[id]; !exists || seen {
			t.Fatalf("duplicate/completed/wrong request ID: %v", response)
		}
		ids[id] = true
		assertAdapterError(t, response, id, true, "connection_lost", reconnectAdvice)
	}
	client.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	if response := client.receive(); response["id"] != float64(3) || response["result"] == nil {
		t.Fatalf("no service after the truncated frame: %v", response)
	}
	client.finish()
}

func TestAdapterReconnectRestoresSessionWithoutReplay(t *testing.T) {
	queued := make(chan struct{})
	client := startFakeBrokerAdapter(t, func(conn net.Conn, reader *bufio.Reader) {
		expectFrame(t, reader, testInitialize)
		answer(conn, "1")
		expectFrame(t, reader, testInitialized)
		_, _ = reader.ReadString('\n') // The tool call; its outcome stays unknown.
	}, func(conn net.Conn, reader *bufio.Reader) {
		expectFrame(t, reader, testInitialize)
		<-queued // The adapter has no usable connection yet.
		answer(conn, "1")
		expectFrame(t, reader, testInitialized)
		expectFrame(t, reader, `{"jsonrpc":"2.0","id":3,"method":"tools/call"}`)
		answer(conn, "3")
		_, _ = reader.ReadString('\n')
	})
	client.send(testInitialize)
	if response := client.receive(); response["id"] != float64(1) || response["result"] == nil {
		t.Fatalf("initialize failed: %v", response)
	}
	client.send(testInitialized)
	client.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call"}`)
	assertAdapterError(t, client.receive(), float64(2), true, "connection_lost", reconnectAdvice)
	client.send(`{"jsonrpc":"2.0","id":3,"method":"tools/call"}`)
	close(queued)
	// The next answer is for the queued request, not for the repeated initialize.
	if response := client.receive(); response["id"] != float64(3) || response["result"] == nil {
		t.Fatalf("queued request was not served: %v", response)
	}
	client.finish()
}

func TestAdapterAnswersInterruptedInitializeOnce(t *testing.T) {
	client := startFakeBrokerAdapter(t, func(conn net.Conn, reader *bufio.Reader) {
		expectFrame(t, reader, testInitialize)
	}, func(conn net.Conn, reader *bufio.Reader) {
		expectFrame(t, reader, testInitialize)
		answer(conn, "1")
		expectFrame(t, reader, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
		answer(conn, "2")
		_, _ = reader.ReadString('\n')
	})
	client.send(testInitialize)
	if response := client.receive(); response["id"] != float64(1) || response["result"] == nil {
		t.Fatalf("interrupted initialize was not answered: %v", response)
	}
	client.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if response := client.receive(); response["id"] != float64(2) {
		t.Fatalf("initialize answered twice: %v", response)
	}
	client.finish()
}

func TestAdapterGivesUpAfterRepeatedQuickLosses(t *testing.T) {
	lose := func(conn net.Conn, reader *bufio.Reader) { expectFrame(t, reader, testInitialize) }
	serve := func(conn net.Conn, reader *bufio.Reader) {
		expectFrame(t, reader, testInitialize)
		answer(conn, "1")
		_, _ = reader.ReadString('\n')
	}
	t.Run("quick", func(t *testing.T) {
		client := startFakeBrokerAdapter(t, lose, lose, lose, serve)
		client.send(testInitialize)
		assertAdapterError(t, client.receive(), float64(1), true, "connection_lost", restartAdvice)
		if raw, err := client.reader.ReadBytes('\n'); len(raw) != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("unexpected trailing output: %s %v", raw, err)
		}
		if err := <-client.done; err == nil || !strings.Contains(err.Error(), "connection_lost") {
			t.Fatalf("adapter did not give up: %v", err)
		}
	})
	t.Run("after stable connections", func(t *testing.T) {
		stable := adapterStableConnection
		adapterStableConnection = 0
		defer func() { adapterStableConnection = stable }()
		client := startFakeBrokerAdapter(t, lose, lose, lose, serve)
		client.send(testInitialize)
		if response := client.receive(); response["result"] == nil {
			t.Fatalf("losses of stable connections were counted: %v", response)
		}
		client.finish()
	})
}

func TestAdapterFailureFlushIsBoundedWhenClientDoesNotRead(t *testing.T) {
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	requests := &adapterRequests{pending: make(map[string]*adapterRequest)}
	for i := 0; i < 16; i++ {
		key, _, _ := requests.receive([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, i)))
		requests.sent(key)
	}
	done := make(chan error, 1)
	started := time.Now()
	go func() { done <- failAdapter(requests, writer, "connection_lost", io.EOF, "broker.log") }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "cannot deliver MCP error") {
			t.Fatalf("missing output failure: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("failure reporting blocked indefinitely on stdout")
	}
	if time.Since(started) > adapterFailureGrace+time.Second {
		t.Fatal("failure grace applied per request rather than per flush")
	}
}

func TestBrokerLossExitIsBoundedWithUnreadStdoutPipe(t *testing.T) {
	binary := buildBrokerBinary(t)
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("BROKER_FAKE_ROOT", root)
	t.Setenv("LOG_LEVEL", "FATAL")
	t.Cleanup(func() { cleanupTestBroker(t, state) })
	client, err := startTestAdapter(binary, root, state, "--request-timeout", "10s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if client.cmd.ProcessState == nil {
			_ = client.cmd.Process.Kill()
			_ = client.cmd.Wait()
		}
		_ = client.input.Close()
	})
	if err = client.initialize(); err != nil {
		t.Fatal(err)
	}
	document := filepath.Join(root, "main.go")
	if err = os.WriteFile(document, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "stall"), []byte("yes"), 0600); err != nil {
		t.Fatal(err)
	}
	// The error response echoes this valid string ID and fills the unread OS
	// stdout pipe. Close must interrupt that native write, not just io.Pipe.
	wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": strings.Repeat("x", 1024*1024), "method": "tools/call", "params": map[string]any{"name": "hover", "arguments": map[string]any{"filePath": document, "line": 1, "column": 1}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.input.Write(append(wire, '\n')); err != nil {
		t.Fatal(err)
	}
	await(t, 2*time.Second, func() bool { _, err := os.Stat(filepath.Join(root, "request-seen")); return err == nil }, "hover did not reach LSP")
	descriptors, _ := filepath.Glob(filepath.Join(state, "*.json"))
	if len(descriptors) != 1 {
		t.Fatal("missing broker descriptor")
	}
	data, err := os.ReadFile(descriptors[0])
	if err != nil {
		t.Fatal(err)
	}
	var endpoint brokerEndpoint
	if err = json.Unmarshal(data, &endpoint); err != nil {
		t.Fatal(err)
	}
	process, err := os.FindProcess(endpoint.PID)
	if err != nil {
		t.Fatal(err)
	}
	if err = process.Kill(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- client.cmd.Wait() }()
	select {
	case err = <-done:
		if err == nil {
			t.Fatal("unread error produced successful exit")
		}
	case <-time.After(5 * time.Second):
		_ = client.cmd.Process.Kill()
		<-done
		t.Fatal("native stdout pipe blocked adapter failure reporting")
	}
	if !strings.Contains(client.errors.String(), "cannot deliver MCP error") {
		t.Fatalf("missing bounded-flush diagnosis: %s", client.errors.String())
	}
}

type adapterBuffer struct{ bytes.Buffer }

func (*adapterBuffer) Close() error { return nil }

func TestAdapterLargeNumericIDsStayDistinctDuringFailure(t *testing.T) {
	requests := &adapterRequests{pending: make(map[string]*adapterRequest)}
	ids := []string{"9007199254740992", "9007199254740993"}
	keys := map[string]bool{}
	for _, id := range ids {
		key, rejection, accepted := requests.receive([]byte(`{"jsonrpc":"2.0","id":` + id + `,"method":"ping"}`))
		if !accepted || rejection != "" || keys[key] {
			t.Fatalf("distinct integer ID collided: %s %s", id, rejection)
		}
		keys[key] = true
		requests.sent(key)
	}
	if adapterID(json.RawMessage(`1.0`)) != adapterID(json.RawMessage(`1`)) {
		t.Fatal("equivalent numeric IDs do not correlate")
	}
	var output adapterBuffer
	if err := failAdapter(requests, &output, "connection_lost", io.EOF, "broker.log"); err == nil {
		t.Fatal("failure missing")
	}
	returned := map[string]bool{}
	scanner := bufio.NewScanner(&output)
	for scanner.Scan() {
		var response struct {
			ID    json.RawMessage `json:"id"`
			Error struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if response.Error.Code != brokerUnavailableCode || returned[string(response.ID)] {
			t.Fatalf("wrong or duplicate failure ID: %s", response.ID)
		}
		returned[string(response.ID)] = true
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if !returned[id] {
			t.Fatalf("failure lost numeric ID %s", id)
		}
	}
}
func TestSharedBrokerPreservesLargeNumericResponseIDs(t *testing.T) {
	binary := buildBrokerBinary(t)
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("BROKER_FAKE_ROOT", root)
	t.Cleanup(func() { cleanupTestBroker(t, state) })
	client, err := startTestAdapter(binary, root, state)
	if err != nil {
		t.Fatal(err)
	}
	defer client.close(t)
	if err = client.initialize(); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"ping", "unknown/test-method"} {
		ids := map[string]bool{"9007199254740992": false, "9007199254740993": false}
		for id := range ids {
			if _, err = fmt.Fprintln(client.input, `{"jsonrpc":"2.0","id":`+id+`,"method":"`+method+`"}`); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < len(ids); i++ {
			line, err := client.reader.ReadBytes('\n')
			if err != nil {
				t.Fatal(err)
			}
			var response struct {
				ID     json.RawMessage `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			if err = json.Unmarshal(line, &response); err != nil {
				t.Fatal(err)
			}
			key := string(response.ID)
			seen, exists := ids[key]
			if !exists || seen {
				t.Fatalf("broker rounded or duplicated response ID: %s", line)
			}
			ids[key] = true
			if method == "ping" && response.Result == nil {
				t.Fatalf("ping ID falsely rejected: %s", line)
			}
			if method != "ping" && (response.Error == nil || response.Error.Code != -32601) {
				t.Fatalf("method error lost ID: %s", line)
			}
		}
	}
}
