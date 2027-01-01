package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/isaacphi/mcp-language-server/internal/protocol"
	"github.com/isaacphi/mcp-language-server/internal/version"
)

type Client struct {
	Cmd            *exec.Cmd
	stdin          io.WriteCloser
	stdout         *bufio.Reader
	stderr         io.ReadCloser
	writeGate      chan struct{}
	writeOnce      sync.Once
	fileGate       chan struct{}
	fileOnce       sync.Once
	abortOnce      sync.Once
	stdoutPipe     io.ReadCloser
	processTree    *processTree
	requestTimeout atomic.Int64
	activityMu     sync.Mutex
	activity       map[string]Activity
	failure        atomic.Pointer[failureSnapshot]
	done           chan struct{}
	messagesDone   chan struct{}
	doneOnce       sync.Once
	closeOnce      sync.Once
	closeErr       error

	// Request ID counter
	nextID atomic.Int32

	// Response handlers
	handlers   map[string]chan *Message
	handlersMu sync.RWMutex

	// Server request handlers
	serverRequestHandlers map[string]ServerRequestHandler
	serverHandlersMu      sync.RWMutex

	// Notification handlers
	notificationHandlers   map[string]NotificationHandler
	notificationMu         sync.RWMutex
	fileWatchMu            sync.Mutex
	fileWatchHandler       FileWatchHandler
	fileWatchRegistrations map[string][]protocol.FileSystemWatcher

	// Diagnostic cache
	diagnostics          map[protocol.DocumentUri]diagnosticState
	diagnosticsChanged   chan struct{}
	diagnosticsMu        sync.RWMutex
	pullDiagnostics      atomic.Bool
	diagnosticIdentifier string

	// Files are currently opened by the LSP
	openFiles   map[string]*OpenFileInfo
	openFilesMu sync.RWMutex
	fileUses    uint64 // Orders OpenFileInfo.used; guarded by openFilesMu.
	keepOpen    atomic.Bool

	versionedDiagnostics atomic.Bool
}

func NewClient(command string, args ...string) (*Client, error) {
	return NewClientInWorkspace("", 60*time.Second, command, args...)
}

func NewClientInWorkspace(workspace string, timeout time.Duration, command string, args ...string) (*Client, error) {
	cmd := exec.Command(command, args...)
	cmd.Dir = workspace
	configureProcess(cmd)
	// Copy env
	cmd.Env = os.Environ()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdin pipe: %w", err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	client := &Client{
		Cmd:                   cmd,
		stdin:                 stdin,
		stdout:                bufio.NewReader(stdout),
		stdoutPipe:            stdout,
		stderr:                stderr,
		handlers:              make(map[string]chan *Message),
		notificationHandlers:  make(map[string]NotificationHandler),
		serverRequestHandlers: make(map[string]ServerRequestHandler),
		diagnostics:           make(map[protocol.DocumentUri]diagnosticState),
		diagnosticsChanged:    make(chan struct{}),
		openFiles:             make(map[string]*OpenFileInfo),
		done:                  make(chan struct{}),
		messagesDone:          make(chan struct{}),
	}

	client.SetRequestTimeout(timeout)

	// Start the LSP server process
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start LSP server: %w", err)
	}

	tree, err := attachProcessTree(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("cannot contain LSP process tree: %w", err)
	}
	client.processTree = tree

	// Handle stderr in a separate goroutine with proper logging
	go drainStderr(stderr)

	// Start message handling loop
	go client.handleMessages()

	return client, nil
}

func (c *Client) RegisterNotificationHandler(method string, handler NotificationHandler) {
	c.notificationMu.Lock()
	defer c.notificationMu.Unlock()
	c.notificationHandlers[method] = handler
}

func (c *Client) RegisterServerRequestHandler(method string, handler ServerRequestHandler) {
	c.serverHandlersMu.Lock()
	defer c.serverHandlersMu.Unlock()
	c.serverRequestHandlers[method] = handler
}

func (c *Client) InitializeLSPClient(ctx context.Context, workspaceDir string) (*protocol.InitializeResult, error) {
	// Register handlers before initialize completes so the server cannot race its
	// first request or notification against handler setup.
	c.RegisterServerRequestHandler("workspace/applyEdit", HandleApplyEdit)
	c.RegisterServerRequestHandler("workspace/configuration", HandleWorkspaceConfiguration)
	c.RegisterServerRequestHandler("client/registerCapability", c.HandleRegisterCapability)
	c.RegisterServerRequestHandler("client/unregisterCapability", c.HandleUnregisterCapability)
	c.RegisterServerRequestHandler("workspace/diagnostic/refresh", func(json.RawMessage) (any, error) { return nil, nil })
	c.RegisterNotificationHandler("window/showMessage", HandleServerMessage)
	c.RegisterNotificationHandler("textDocument/publishDiagnostics",
		func(params json.RawMessage) { HandleDiagnostics(c, params) })

	initParams := &protocol.InitializeParams{
		WorkspaceFoldersInitializeParams: protocol.WorkspaceFoldersInitializeParams{
			WorkspaceFolders: []protocol.WorkspaceFolder{
				{
					URI:  protocol.URI(protocol.URIFromPath(workspaceDir)),
					Name: workspaceDir,
				},
			},
		},

		XInitializeParams: protocol.XInitializeParams{
			ProcessID: int32(os.Getpid()),
			ClientInfo: &protocol.ClientInfo{
				Name:    "mcp-language-server",
				Version: version.Version,
			},
			RootPath: workspaceDir,
			RootURI:  protocol.URIFromPath(workspaceDir),
			Capabilities: protocol.ClientCapabilities{
				Workspace: protocol.WorkspaceClientCapabilities{
					Configuration: true,
					DidChangeConfiguration: protocol.DidChangeConfigurationClientCapabilities{
						DynamicRegistration: true,
					},
					DidChangeWatchedFiles: protocol.DidChangeWatchedFilesClientCapabilities{
						DynamicRegistration:    true,
						RelativePatternSupport: true,
					},
				},
				TextDocument: protocol.TextDocumentClientCapabilities{
					Synchronization: &protocol.TextDocumentSyncClientCapabilities{
						DynamicRegistration: true,
						DidSave:             true,
					},
					Completion: protocol.CompletionClientCapabilities{
						CompletionItem: protocol.ClientCompletionItemOptions{},
					},
					CodeLens: &protocol.CodeLensClientCapabilities{
						DynamicRegistration: true,
					},
					DocumentSymbol: protocol.DocumentSymbolClientCapabilities{},
					CodeAction: protocol.CodeActionClientCapabilities{
						CodeActionLiteralSupport: protocol.ClientCodeActionLiteralOptions{
							CodeActionKind: protocol.ClientCodeActionKindOptions{
								ValueSet: []protocol.CodeActionKind{},
							},
						},
					},
					PublishDiagnostics: protocol.PublishDiagnosticsClientCapabilities{
						VersionSupport: true,
					},
					Diagnostic: &protocol.DiagnosticClientCapabilities{},
					SemanticTokens: protocol.SemanticTokensClientCapabilities{
						Requests: protocol.ClientSemanticTokensRequestOptions{
							Range: &protocol.Or_ClientSemanticTokensRequestOptions_range{},
							Full:  &protocol.Or_ClientSemanticTokensRequestOptions_full{},
						},
						TokenTypes:     []string{},
						TokenModifiers: []string{},
						Formats:        []protocol.TokenFormat{},
					},
				},
				Window: protocol.WindowClientCapabilities{},
			},
			InitializationOptions: map[string]any{
				"codelenses": map[string]bool{
					"generate":           true,
					"regenerate_cgo":     true,
					"test":               true,
					"tidy":               true,
					"upgrade_dependency": true,
					"vendor":             true,
					"vulncheck":          false,
				},
			},
		},
	}

	var result protocol.InitializeResult
	if err := c.Call(ctx, "initialize", initParams, &result); err != nil {
		return nil, fmt.Errorf("initialize failed: %w", err)
	}
	c.pullDiagnostics.Store(result.Capabilities.DiagnosticProvider != nil)
	if provider := result.Capabilities.DiagnosticProvider; provider != nil {
		data, err := json.Marshal(provider)
		if err != nil {
			return nil, err
		}
		var options protocol.DiagnosticOptions
		if err := json.Unmarshal(data, &options); err != nil {
			return nil, err
		}
		c.diagnosticIdentifier = options.Identifier
	}

	// Notify the LSP server
	err := c.Initialized(ctx, protocol.InitializedParams{})
	if err != nil {
		return nil, fmt.Errorf("initialization failed: %w", err)
	}

	// LSP sepecific Initialization
	path := strings.ToLower(c.Cmd.Path)
	switch {
	case strings.Contains(path, "typescript-language-server"):
		err := initializeTypescriptLanguageServer(ctx, c, workspaceDir)
		if err != nil {
			return nil, err
		}
	}

	return &result, nil
}

func (c *Client) Close() error {
	c.closeOnce.Do(func() { c.closeErr = c.close() })
	return c.closeErr
}

// Drain arbitrarily long stderr lines in bounded chunks, keeping the child
// from blocking on a full pipe without allocating an unbounded log line.
func drainStderr(stderr io.Reader) {
	reader := bufio.NewReaderSize(stderr, 16*1024)
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(chunk) != 0 {
			processLogger.Info("%s", strings.TrimSuffix(string(chunk), "\n"))
		}
		if err != nil && err != bufio.ErrBufferFull {
			if err != io.EOF {
				lspLogger.Debug("LSP stderr closed: %v", err)
			}
			return
		}
	}
}

func (c *Client) close() error {
	// Start the backstop BEFORE any pipe write or file-sync lock acquisition.
	// Closing stdin deliberately does not acquire the write gate: it unblocks writers.
	killTimer := time.AfterFunc(2*time.Second, c.Abort)
	defer killTimer.Stop()
	// Try to close all open files first
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	// Attempt to close files but continue shutdown regardless
	c.CloseAllFiles(ctx)

	if err := c.Shutdown(ctx); err != nil {
		lspLogger.Debug("LSP shutdown: %v", err)
	}
	if err := c.Exit(ctx); err != nil {
		lspLogger.Debug("LSP exit: %v", err)
	}

	// Close stdin to signal the server
	if err := c.stdin.Close(); err != nil {
		lspLogger.Error("Failed to close stdin: %v", err)
	}

	// Wait for process to exit
	err := c.Cmd.Wait()
	if c.processTree != nil {
		c.processTree.close()
	}
	c.doneOnce.Do(func() { close(c.done) })
	return err
}

type ServerState int

const (
	StateStarting ServerState = iota
	StateReady
	StateError
)

func (c *Client) WaitForServerReady(ctx context.Context) error {
	// TODO: wait for specific messages or poll workspace/symbol
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return fmt.Errorf("LSP closed during startup")
	case <-timer.C:
		return nil
	}
}

type OpenFileInfo struct {
	Version int32
	URI     protocol.DocumentUri
	Text    string
	used    uint64
}

func (c *Client) OpenFile(ctx context.Context, filepath string) error {
	_, _, err := c.ensureFileOpen(ctx, filepath)
	return err
}

func (c *Client) ensureFileOpen(ctx context.Context, filePath string) (int32, bool, error) {
	return c.syncFile(ctx, filePath, false)
}

// Serialize document lifecycle operations without holding a state lock during
// pipe writes: the receive loop must remain able to handle diagnostics.
func (c *Client) syncFile(ctx context.Context, filePath string, requireOpen bool) (int32, bool, error) {
	ctx, cancel := c.bounded(ctx)
	defer cancel()
	if err := acquire(ctx, &c.fileOnce, &c.fileGate, c.done); err != nil {
		return 0, false, err
	}
	defer release(c.fileGate)
	uri := protocol.URIFromPath(filePath)
	content, err := os.ReadFile(filePath)
	if err != nil {
		return 0, false, fmt.Errorf("error reading file: %w", err)
	}
	c.openFilesMu.Lock()
	previous := c.openFiles[string(uri)]
	if !requireOpen { // A watcher notification is not a use.
		c.fileUses++
	}
	used := c.fileUses
	if previous != nil && requireOpen {
		used = previous.used
	} else if previous != nil {
		previous.used = used
	}
	c.openFilesMu.Unlock()
	if previous == nil && requireOpen {
		return 0, false, fmt.Errorf("cannot notify change for unopened file: %s", filePath)
	}
	text := string(content)
	if previous != nil && previous.Text == text {
		return previous.Version, false, nil
	}
	version := int32(1)
	if previous != nil {
		version = previous.Version + 1
	}
	current := &OpenFileInfo{Version: version, URI: uri, Text: text, used: used}
	c.openFilesMu.Lock()
	c.openFiles[string(uri)] = current
	c.openFilesMu.Unlock()
	c.diagnosticsMu.Lock()
	delete(c.diagnostics, uri)
	c.diagnosticsMu.Unlock()
	if previous == nil {
		err = c.Notify(ctx, "textDocument/didOpen", protocol.DidOpenTextDocumentParams{
			TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: DetectLanguageID(string(uri)), Version: version, Text: text},
		})
	} else {
		err = c.Notify(ctx, "textDocument/didChange", protocol.DidChangeTextDocumentParams{
			TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri}, Version: version},
			ContentChanges: []protocol.TextDocumentContentChangeEvent{{Value: protocol.TextDocumentContentChangeWholeDocument{Text: text}}},
		})
	}
	if err != nil {
		c.openFilesMu.Lock()
		if previous == nil {
			delete(c.openFiles, string(uri))
		} else {
			c.openFiles[string(uri)] = previous
		}
		c.openFilesMu.Unlock()
		return 0, false, err
	}
	return version, true, nil
}

func (c *Client) NotifyChange(ctx context.Context, filePath string) error {
	_, _, err := c.syncFile(ctx, filePath, true)
	return err
}

func (c *Client) CloseFile(ctx context.Context, filePath string) error {
	ctx, cancel := c.bounded(ctx)
	defer cancel()
	if err := acquire(ctx, &c.fileOnce, &c.fileGate, c.done); err != nil {
		return err
	}
	defer release(c.fileGate)
	uri := protocol.URIFromPath(filePath)
	c.openFilesMu.Lock()
	previous := c.openFiles[string(uri)]
	delete(c.openFiles, string(uri))
	c.openFilesMu.Unlock()
	if previous == nil {
		return nil
	}
	err := c.Notify(ctx, "textDocument/didClose", protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}})
	if err != nil {
		c.openFilesMu.Lock()
		c.openFiles[string(uri)] = previous
		c.openFilesMu.Unlock()
	}
	return err
}

// CloseLeastRecentlyUsed closes documents until at most limit are open. Call it
// only while no operation is using an open document.
func (c *Client) CloseLeastRecentlyUsed(ctx context.Context, limit int) error {
	if c.keepOpen.Load() {
		return nil
	}
	uris := c.openURIs()
	for _, uri := range uris[:max(0, len(uris)-limit)] {
		if err := c.CloseFile(ctx, uri.Path()); err != nil {
			return err
		}
	}
	return nil
}

// openURIs lists the open documents, least recently used first.
func (c *Client) openURIs() []protocol.DocumentUri {
	c.openFilesMu.RLock()
	defer c.openFilesMu.RUnlock()
	files := make([]*OpenFileInfo, 0, len(c.openFiles))
	for _, file := range c.openFiles {
		files = append(files, file)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].used < files[j].used })
	uris := make([]protocol.DocumentUri, len(files))
	for i, file := range files {
		uris[i] = file.URI
	}
	return uris
}

func (c *Client) IsFileOpen(filepath string) bool {
	uri := string(protocol.URIFromPath(filepath))
	c.openFilesMu.RLock()
	defer c.openFilesMu.RUnlock()
	_, exists := c.openFiles[uri]
	return exists
}

// CloseAllFiles closes all currently open files
func (c *Client) CloseAllFiles(ctx context.Context) {
	c.openFilesMu.Lock()
	filesToClose := make([]string, 0, len(c.openFiles))

	// First collect all URIs that need to be closed
	for uri := range c.openFiles {
		// Decode escaped paths and Windows drive letters before closing.
		filePath := protocol.DocumentUri(uri).Path()
		filesToClose = append(filesToClose, filePath)
	}
	c.openFilesMu.Unlock()

	// Then close them all
	for _, filePath := range filesToClose {
		err := c.CloseFile(ctx, filePath)
		if err != nil {
			lspLogger.Error("Error closing file %s: %v", filePath, err)
		}
	}

	lspLogger.Debug("Closed %d files", len(filesToClose))
}

func (c *Client) GetFileDiagnostics(uri protocol.DocumentUri) []protocol.Diagnostic {
	c.diagnosticsMu.RLock()
	defer c.diagnosticsMu.RUnlock()

	return append([]protocol.Diagnostic(nil), c.diagnostics[uri].Diagnostics...)
}
