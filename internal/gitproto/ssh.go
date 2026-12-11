package gitproto

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"

	"entire.io/entire/git-sync/internal/sanitize"
)

// SSHLookPath is replaceable in tests.
var SSHLookPath = exec.LookPath

// SSHConn represents a Git transport over the local ssh binary.
type SSHConn struct {
	Label       string
	EndpointURL *url.URL
	sshPath     string
	progressOut io.Writer
}

// NewSSHConn creates a new SSH transport connection backed by the local ssh
// binary.
func NewSSHConn(ep *url.URL, label string) (*SSHConn, error) {
	sshPath, err := SSHLookPath("ssh")
	if err != nil {
		return nil, fmt.Errorf("locate ssh binary: %w", err)
	}
	normalizeEndpointPath(ep)
	return &SSHConn{
		Label:       label,
		EndpointURL: ep,
		sshPath:     sshPath,
	}, nil
}

func (c *SSHConn) Endpoint() *url.URL { return c.EndpointURL }

func (c *SSHConn) ProgressWriter() io.Writer { return c.progressOut }

func (c *SSHConn) SetProgressWriter(w io.Writer) { c.progressOut = w }

func (c *SSHConn) Close() error { return nil }

func (c *SSHConn) RequestInfoRefs(ctx context.Context, service string, gitProtocol string) ([]byte, error) {
	cmd, stderr, err := c.startRPC(ctx, service, gitProtocol)
	if err != nil {
		return nil, err
	}
	return requestInfoRefsWithCommand(ctx, service, cmd, stderr)
}

func requestInfoRefsWithCommand(ctx context.Context, service string, cmd *sshCommand, stderr *sshCommandError) ([]byte, error) {
	if err := cmd.Stdin.Close(); err != nil {
		return nil, fmt.Errorf("close ssh stdin for %s: %w", service, errors.Join(err, cleanupSSHCommand(cmd)))
	}
	data, readErr := readCappedAdvertisement(cmd.Stdout, service+" advertisement")
	if readErr != nil {
		// Tear the command down before returning. We have stopped reading, so
		// a remote that is still writing blocks forever on a full pipe and
		// cmd.Wait never returns — which would turn the read limit into a
		// hang. cleanupSSHCommand closes stdout first, so the write side fails
		// and the process exits. Its resulting non-zero exit is the expected
		// consequence of that teardown rather than the cause, so readErr stays
		// the reported failure; stderr.wrap still attaches ssh's own output.
		//nolint:errcheck // teardown status is a side effect of readErr, not the cause
		_ = cleanupSSHCommand(cmd)
		if ctx.Err() != nil {
			return nil, errors.Join(ctx.Err(), readErr)
		}
		return nil, fmt.Errorf("%s info-refs: %w", service, stderr.wrap(readErr))
	}
	waitErr := cmd.wait()
	if ctx.Err() != nil {
		return nil, errors.Join(ctx.Err(), stderr.wrap(waitErr))
	}
	if len(data) > 0 {
		return data, nil
	}
	if waitErr != nil {
		return nil, fmt.Errorf("%s info-refs: %w", service, stderr.wrap(waitErr))
	}
	return data, nil
}

func (c *SSHConn) PostRPCStreamBody(ctx context.Context, service string, body io.Reader, v2 bool, phase string) (io.ReadCloser, error) {
	_ = phase // phase labels are HTTP-only today; SSH transport has no per-RPC stats tagging
	gitProtocol := ""
	if v2 {
		gitProtocol = GitProtocolV2
	}
	cmd, stderr, err := c.startRPC(ctx, service, gitProtocol)
	if err != nil {
		return nil, err
	}
	// Like git: read refs before sending.
	// A cancelled ctx kills ssh, which can read as an empty advertisement;
	// don't send the request then.
	stdout, err := discardSSHAdvertisement(cmd.Stdout)
	if err != nil || ctx.Err() != nil {
		_ = cmd.Stdin.Close()
		_ = cmd.Stdout.Close()
		waitErr := cmd.wait()
		if ctx.Err() != nil {
			return nil, errors.Join(ctx.Err(), stderr.wrap(err), waitErr)
		}
		return nil, fmt.Errorf("%s advertisement: %w", service, errors.Join(stderr.wrap(err), waitErr))
	}
	copyErr := make(chan error, 1)
	go func() {
		_, err := io.Copy(cmd.Stdin, body)
		closeErr := cmd.Stdin.Close()
		if err != nil {
			copyErr <- err
			return
		}
		copyErr <- closeErr
	}()
	return &sshRPCStream{
		ctx:     ctx,
		stdout:  stdout,
		wait:    cmd.wait,
		copyErr: copyErr,
		stderr:  stderr,
	}, nil
}

// openUploadPackV2 starts one upload-pack for every fetch command of a
// protocol v2 negotiation. A v2 upload-pack waits for the next command after
// each response, so the rounds share one ssh connection.
func (c *SSHConn) openUploadPackV2(ctx context.Context) (*sshV2Session, error) {
	cmd, stderr, err := c.startRPC(ctx, "git-upload-pack", GitProtocolV2)
	if err != nil {
		return nil, err
	}
	stdout, err := discardSSHAdvertisement(cmd.Stdout)
	if err != nil || ctx.Err() != nil {
		_ = cmd.Stdin.Close()
		_ = cmd.Stdout.Close()
		waitErr := cmd.wait()
		if ctx.Err() != nil {
			return nil, errors.Join(ctx.Err(), stderr.wrap(err), waitErr)
		}
		return nil, fmt.Errorf("git-upload-pack advertisement: %w", errors.Join(stderr.wrap(err), waitErr))
	}
	return &sshV2Session{ctx: ctx, cmd: cmd, stdout: stdout, stderr: stderr}, nil
}

// sshV2Session is one upload-pack over ssh that serves several v2 commands.
type sshV2Session struct {
	ctx    context.Context
	cmd    *sshCommand
	stdout io.ReadCloser
	stderr *sshCommandError

	closeOnce sync.Once
	closeErr  error
}

// command writes body and returns the session's output, where the response
// follows. The output is not an io.Closer, as it stays open for the next
// command. upload-pack reads a whole command before it answers, so the write
// cannot block on a response nobody reads.
func (s *sshV2Session) command(_ context.Context, body []byte) (io.Reader, error) {
	if _, err := s.cmd.Stdin.Write(body); err != nil {
		return nil, fmt.Errorf("write upload-pack command: %w", s.stderr.wrap(err))
	}
	return struct{ io.Reader }{s.stdout}, nil
}

// Close ends upload-pack. Closing its input makes it exit once it has
// written what it was asked for. Whatever it still writes is read, up to a
// bound, so that ssh does not die on a broken pipe after a complete fetch.
func (s *sshV2Session) Close() error {
	s.closeOnce.Do(func() {
		stdinErr := s.cmd.Stdin.Close()
		//nolint:errcheck // a read error here also surfaces from Close or wait
		_, _ = io.CopyN(io.Discard, s.stdout, maxTrailingResponseBytes)
		stdoutErr := s.stdout.Close()
		s.closeErr = errors.Join(stdinErr, stdoutErr, s.stderr.wrap(s.cmd.wait()))
		if s.ctx.Err() != nil {
			s.closeErr = errors.Join(s.ctx.Err(), s.closeErr)
		}
	})
	return s.closeErr
}

func (c *SSHConn) startRPC(ctx context.Context, service string, gitProtocol string) (*sshCommand, *sshCommandError, error) {
	args, err := sshInvocationArgs(c.EndpointURL, service, gitProtocol)
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.CommandContext(ctx, c.sshPath, args...)
	cmd.Env = sshEnv(os.Environ(), gitProtocol)
	stderr := &sshCommandError{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("open ssh stdout for %s: %w", service, err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("open ssh stdin for %s: %w", service, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start ssh for %s: %w", service, stderr.wrap(err))
	}
	return &sshCommand{Cmd: cmd, Stdin: stdin, Stdout: stdout}, stderr, nil
}

func sshInvocationArgs(ep *url.URL, service string, gitProtocol string) ([]string, error) {
	destination, err := sshDestination(ep)
	if err != nil {
		return nil, err
	}
	remoteCommand, err := sshRemoteCommand(ep, service)
	if err != nil {
		return nil, err
	}
	args := []string{"-o", "BatchMode=yes"}
	if gitProtocol != "" {
		// Like git; servers may ignore it.
		args = append(args, "-o", "SendEnv=GIT_PROTOCOL")
	}
	if port := ep.Port(); port != "" {
		if err := rejectOptionLike("SSH port", port); err != nil {
			return nil, err
		}
		args = append(args, "-p", port)
	}
	// The "--" terminates ssh option parsing so the destination can never be
	// consumed as a flag; rejectOptionLike below is the portable primary guard
	// (older clients ignore unknown operands but all support "--").
	args = append(args, "--", destination, remoteCommand)
	return args, nil
}

func sshDestination(ep *url.URL) (string, error) {
	if ep == nil || ep.Hostname() == "" {
		return "", errors.New("missing SSH host")
	}
	host := ep.Hostname()
	if err := rejectOptionLike("SSH host", host); err != nil {
		return "", err
	}
	if ep.User != nil && ep.User.Username() != "" {
		user := ep.User.Username()
		if err := rejectOptionLike("SSH username", user); err != nil {
			return "", err
		}
		return user + "@" + host, nil
	}
	return host, nil
}

// rejectOptionLike refuses a destination component that begins with "-". Such
// a value would be parsed by ssh as an option rather than an operand — e.g. a
// host of "-oProxyCommand=..." turns into arbitrary local command execution
// (the class of git's CVE-2017-1000117) — and is never a legitimate host,
// username, or port.
func rejectOptionLike(what, value string) error {
	if strings.HasPrefix(value, "-") {
		return fmt.Errorf("refusing %s %q: must not begin with '-'", what, value)
	}
	return nil
}

// sshRemoteCommand builds the command string sshd hands to the remote login
// shell. Every interpolated component must therefore be shell-quoted.
//
// The path is quoted in full, including any leading "~". Exempting the tilde
// segment so the remote shell would expand it — as this used to — left
// everything up to the first slash unquoted, and a SCP-style URL puts
// attacker-influenced text there: "git@host:~a;id/repo.git" produced the
// remote command `git-upload-pack ~a;id/'repo.git'`, executing `id` on the
// remote host. Quoting costs nothing, because "~" expansion does not depend on
// the shell here: git-upload-pack resolves the path through enter_repo(),
// which interpolates a leading "~" itself. Canonical git quotes the whole path
// for the same reason.
func sshRemoteCommand(ep *url.URL, service string) (string, error) {
	if ep == nil || ep.Path == "" {
		return "", errors.New("missing SSH repository path")
	}
	return service + " " + shellQuote(ep.Path), nil
}

// sshEnv sets GIT_PROTOCOL only when requested.
func sshEnv(base []string, gitProtocol string) []string {
	env := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if !strings.HasPrefix(kv, "GIT_PROTOCOL=") {
			env = append(env, kv)
		}
	}
	if gitProtocol != "" {
		env = append(env, "GIT_PROTOCOL="+gitProtocol)
	}
	return env
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

type sshCommand struct {
	Cmd    *exec.Cmd
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	waitFn func() error
}

func (c *sshCommand) wait() error {
	if c.waitFn != nil {
		return c.waitFn()
	}
	if err := c.Cmd.Wait(); err != nil {
		return fmt.Errorf("wait for ssh command: %w", err)
	}
	return nil
}

func cleanupSSHCommand(cmd *sshCommand) error {
	if cmd == nil {
		return nil
	}
	var errs []error
	if cmd.Stdout != nil {
		if err := cmd.Stdout.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close ssh stdout: %w", err))
		}
	}
	if err := cmd.wait(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func discardSSHAdvertisement(stdout io.ReadCloser) (io.ReadCloser, error) {
	buffered := bufio.NewReader(stdout)
	header, err := buffered.Peek(4)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return &bufferedReadCloser{Reader: buffered, Closer: stdout}, nil
		}
		return nil, fmt.Errorf("peek SSH advertisement: %w", err)
	}
	if !looksLikePktlineHeader(header) {
		return &bufferedReadCloser{Reader: buffered, Closer: stdout}, nil
	}
	reader := NewPacketReader(buffered)
	for {
		kind, _, err := reader.ReadPacket()
		if err != nil {
			return nil, err
		}
		if kind == PacketFlush {
			break
		}
	}
	return &bufferedReadCloser{Reader: reader.BufReader(), Closer: stdout}, nil
}

func looksLikePktlineHeader(header []byte) bool {
	if len(header) != 4 {
		return false
	}
	var fixed [4]byte
	copy(fixed[:], header)
	switch string(fixed[:]) {
	case "0000", "0001", "0002":
		return true
	}
	_, err := parseHexLength(fixed)
	return err == nil
}

type sshRPCStream struct {
	ctx     context.Context
	stdout  io.ReadCloser
	wait    func() error
	copyErr <-chan error
	stderr  *sshCommandError

	waitOnce sync.Once
	waitErr  error
}

type bufferedReadCloser struct {
	*bufio.Reader
	io.Closer
}

func (s *sshRPCStream) Read(p []byte) (int, error) {
	n, err := s.stdout.Read(p)
	return n, err //nolint:wrapcheck // io.Reader contract requires forwarding EOF and stream errors as-is
}

func (s *sshRPCStream) Close() error {
	closeErr := s.stdout.Close()
	s.waitOnce.Do(func() {
		copyErr := <-s.copyErr
		s.waitErr = errors.Join(copyErr, s.stderr.wrap(s.wait()))
		// Cancellation kills ssh, so the body copy usually fails with EPIPE;
		// report the cancellation, not just the broken pipe.
		if s.ctx != nil && s.ctx.Err() != nil {
			s.waitErr = errors.Join(s.ctx.Err(), s.waitErr)
		}
	})
	return errors.Join(closeErr, s.waitErr)
}

type sshCommandError struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (e *sshCommandError) Write(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.buf.Write(p) //nolint:wrapcheck // io.Writer implementation forwards buffer write errors verbatim
}

// String returns the captured stderr. It is sanitized because ssh relays the
// server's own messages ("remote: ...") through this channel, and the result is
// embedded in errors that reach terminals and logs.
func (e *sshCommandError) String() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return sanitize.Text(strings.TrimSpace(e.buf.String()))
}

func (e *sshCommandError) wrap(err error) error {
	if err == nil {
		return nil
	}
	if msg := e.String(); msg != "" {
		return fmt.Errorf("%w: %s", err, msg)
	}
	return err
}
