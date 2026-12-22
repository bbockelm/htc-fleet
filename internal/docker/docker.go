// Package docker is a small client for the parts of the Docker Engine API that
// htc-zygote uses.
package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// apiVersion is the oldest the client needs: Docker 25 and later speak it, and
// from it on network names are unique.
const apiVersion = "v1.44"

// Client talks to one Docker daemon over its unix socket.
type Client struct {
	socket string
	http   *http.Client
}

// New returns a client for the daemon listening on socket.
func New(socket string) *Client {
	var d net.Dialer
	return &Client{socket: socket, http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return d.DialContext(ctx, "unix", socket)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: time.Minute,
	}}}
}

// Error is a refusal from the daemon.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return "Docker: " + e.Message }

// IsNotFound reports whether the daemon said that the object does not exist.
func IsNotFound(err error) bool { return hasStatus(err, http.StatusNotFound) }

// IsConflict reports whether the daemon said that the object is in use or its
// name is taken.
func IsConflict(err error) bool { return hasStatus(err, http.StatusConflict) }

func hasStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
}

// request sends in as JSON. The caller closes the body.
func (c *Client) request(ctx context.Context, method, path string, query url.Values, in any) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	u := url.URL{Scheme: "http", Host: "docker", Path: "/" + apiVersion + path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("cannot reach Docker at %s: %w", c.socket, err)
	}
	if resp.StatusCode >= 400 {
		defer func() { _ = resp.Body.Close() }()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var msg struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &msg) != nil || msg.Message == "" {
			msg.Message = strings.TrimSpace(string(data))
		}
		if msg.Message == "" {
			msg.Message = resp.Status
		}
		return nil, &Error{Status: resp.StatusCode, Message: msg.Message}
	}
	return resp, nil
}

// do sends a request and decodes the answer into out, unless out is nil.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	resp, err := c.request(ctx, method, path, query, in)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func filter(kv ...string) url.Values {
	m := map[string][]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = append(m[kv[i]], kv[i+1])
	}
	data, _ := json.Marshal(m)
	return url.Values{"filters": {string(data)}}
}

// Info is what matters here about the daemon.
type Info struct {
	ServerVersion   string
	CgroupDriver    string
	SecurityOptions []string
}

// AtLeast reports whether the daemon's version is major or later, as its
// first number says.
func (i Info) AtLeast(major int) bool {
	first, _, _ := strings.Cut(i.ServerVersion, ".")
	n, err := strconv.Atoi(first)
	return err == nil && n >= major
}

// AppArmor reports whether the daemon confines containers with AppArmor.
func (i Info) AppArmor() bool {
	for _, o := range i.SecurityOptions {
		if strings.HasPrefix(o, "name=apparmor") {
			return true
		}
	}
	return false
}

// Info describes the daemon.
func (c *Client) Info(ctx context.Context) (Info, error) {
	var info Info
	return info, c.do(ctx, http.MethodGet, "/info", nil, nil, &info)
}

// HasImage reports whether an image is already here.
func (c *Client) HasImage(ctx context.Context, ref string) (bool, error) {
	err := c.do(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, nil)
	if IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// Pull downloads an image.
func (c *Client) Pull(ctx context.Context, ref string) error {
	resp, err := c.request(ctx, http.MethodPost, "/images/create", url.Values{"fromImage": {ref}}, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// The status is 200 even if the download then fails.
	dec := json.NewDecoder(resp.Body)
	for {
		var line struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&line); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if line.Error != "" {
			return errors.New(line.Error)
		}
	}
	ok, err := c.HasImage(ctx, ref)
	if err == nil && !ok {
		err = errors.New("the download ended without the image")
	}
	return err
}

// RemoveImage removes one reference to an image, and the image with the last.
func (c *Client) RemoveImage(ctx context.Context, ref string) error {
	return c.do(ctx, http.MethodDelete, "/images/"+ref, nil, nil, nil)
}

// Container is a container that exists, running or not.
type Container struct {
	ID        string
	Name      string
	Image     string
	Labels    map[string]string
	State     string // "created", "running", "paused", "exited", "dead", ...
	ExitCode  int
	OOMKilled bool
	StartedAt time.Time
}

// Running reports whether the container has live processes.
func (c *Container) Running() bool { return c.State == "running" || c.State == "paused" }

// Containers lists the containers with a label, given as "key" or "key=value".
func (c *Client) Containers(ctx context.Context, label string) ([]Container, error) {
	var list []struct{ ID string }
	q := filter("label", label)
	q.Set("all", "true")
	if err := c.do(ctx, http.MethodGet, "/containers/json", q, nil, &list); err != nil {
		return nil, err
	}
	var out []Container
	for _, l := range list {
		var d struct {
			ID, Name string
			State    struct {
				Status    string
				ExitCode  int
				OOMKilled bool
				StartedAt time.Time
			}
			Config struct {
				Image  string
				Labels map[string]string
			}
		}
		err := c.do(ctx, http.MethodGet, "/containers/"+l.ID+"/json", nil, nil, &d)
		if IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, Container{
			ID: d.ID, Name: strings.TrimPrefix(d.Name, "/"), Image: d.Config.Image, Labels: d.Config.Labels,
			State: d.State.Status, ExitCode: d.State.ExitCode, OOMKilled: d.State.OOMKilled, StartedAt: d.State.StartedAt,
		})
	}
	return out, nil
}

// ContainerConfig is the body of a create request.
type ContainerConfig struct {
	Image      string
	Hostname   string `json:",omitempty"`
	User       string `json:",omitempty"`
	Env        []string
	Cmd        []string `json:",omitempty"`
	Labels     map[string]string
	HostConfig HostConfig
}

// HostConfig is the part of a create request about the host.
type HostConfig struct {
	NetworkMode    string
	DNS            []string `json:"Dns,omitempty"`
	RestartPolicy  RestartPolicy
	CapDrop        []string
	CapAdd         []string `json:",omitempty"`
	SecurityOpt    []string
	CgroupParent   string
	CgroupnsMode   string            `json:",omitempty"`
	PidMode        string            `json:",omitempty"`
	Mounts         []Mount           `json:",omitempty"`
	Tmpfs          map[string]string `json:",omitempty"`
	Devices        []Device          `json:",omitempty"`
	DeviceRequests []DeviceRequest   `json:",omitempty"`
	ShmSize        int64             `json:",omitempty"`
	PidsLimit      int64             `json:",omitempty"`
	LogConfig      LogConfig
}

// RestartPolicy says what Docker does when the container exits.
type RestartPolicy struct{ Name string }

// Mount is a bind mount or a volume.
type Mount struct {
	Type        string
	Source      string
	Target      string
	ReadOnly    bool         `json:",omitempty"`
	BindOptions *BindOptions `json:",omitempty"`
}

// BindOptions applies to bind mounts.
type BindOptions struct{ Propagation string }

// Device passes a device node through.
type Device struct{ PathOnHost, PathInContainer, CgroupPermissions string }

// DeviceRequest asks a device driver for devices.
type DeviceRequest struct {
	Count        int
	Capabilities [][]string
}

// LogConfig says where a container's output goes.
type LogConfig struct {
	Type   string
	Config map[string]string
}

// Create makes a container without starting it.
func (c *Client) Create(ctx context.Context, name string, cfg *ContainerConfig) (string, error) {
	var out struct{ ID string }
	err := c.do(ctx, http.MethodPost, "/containers/create", url.Values{"name": {name}}, cfg, &out)
	return out.ID, err
}

// Start starts a container.
func (c *Client) Start(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil)
}

// Stop asks a container to exit and kills it after the timeout.
func (c *Client) Stop(ctx context.Context, id string, timeout time.Duration) error {
	q := url.Values{"t": {strconv.Itoa(int(timeout / time.Second))}}
	return c.do(ctx, http.MethodPost, "/containers/"+id+"/stop", q, nil, nil)
}

// Remove kills a container if need be, and removes it with its anonymous volumes.
func (c *Client) Remove(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, "/containers/"+id, url.Values{"force": {"true"}, "v": {"true"}}, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// MaxExecOutput is how much of a command's output Exec keeps.
const MaxExecOutput = 4096

// ErrLongOutput is for a command whose output went past MaxExecOutput, when
// that ends it.
var ErrLongOutput = fmt.Errorf("the command wrote more than %d bytes", MaxExecOutput)

type cutKey struct{}

// CutOutput makes Exec, given the context it returns, stop reading a
// command's output past MaxExecOutput and fail.
func CutOutput(ctx context.Context) context.Context { return context.WithValue(ctx, cutKey{}, true) }

// CutsOutput reports whether ctx came from CutOutput.
func CutsOutput(ctx context.Context) bool { return ctx.Value(cutKey{}) != nil }

// Exec runs a command in a container and returns its exit status and the
// beginning of its output: at most MaxExecOutput bytes.
func (c *Client) Exec(ctx context.Context, id string, cmd []string) (int, string, error) {
	var created struct{ ID string }
	err := c.do(ctx, http.MethodPost, "/containers/"+id+"/exec", nil, map[string]any{
		"Cmd": cmd, "AttachStdout": true, "AttachStderr": true,
	}, &created)
	if err != nil {
		return 0, "", err
	}
	resp, err := c.request(ctx, http.MethodPost, "/exec/"+created.ID+"/start", nil, map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	out := &Limited{Left: MaxExecOutput, Cut: CutsOutput(ctx)}
	var done struct {
		Running  bool
		ExitCode int
	}
	if err := Demultiplex(out, resp.Body); errors.Is(err, ErrLongOutput) {
		// Docker cannot stop it; it ends once it fails to write, or with
		// the container.
		_ = resp.Body.Close()
		for done.Running = true; done.Running && ctx.Err() == nil; time.Sleep(time.Second) {
			if c.do(ctx, http.MethodGet, "/exec/"+created.ID+"/json", nil, nil, &done) != nil {
				break
			}
		}
		return 0, out.String(), err
	} else if err != nil {
		return 0, out.String(), err
	}
	if err := c.do(ctx, http.MethodGet, "/exec/"+created.ID+"/json", nil, nil, &done); err != nil {
		return 0, out.String(), err
	}
	if done.Running {
		return 0, out.String(), errors.New("the command closed its output but still runs")
	}
	return done.ExitCode, out.String(), nil
}

// Limited keeps the first Left bytes written to it and drops the rest, or
// with Cut fails with ErrLongOutput once there is more. It is no
// io.ReaderFrom, so that io.Copy goes through Write.
type Limited struct {
	buf  bytes.Buffer
	Left int
	Cut  bool
}

func (l *Limited) Write(p []byte) (int, error) {
	n := min(len(p), l.Left)
	l.Left -= n
	l.buf.Write(p[:n])
	if l.Cut && n < len(p) {
		return n, ErrLongOutput
	}
	return len(p), nil
}

func (l *Limited) String() string { return l.buf.String() }

// Demultiplex copies a stream in which Docker interleaves stdout and stderr.
func Demultiplex(w io.Writer, r io.Reader) error {
	var header [8]byte
	for {
		if _, err := io.ReadFull(r, header[:]); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(header[4:]))); err != nil {
			return err
		}
	}
}

// Logs copies a container's last lines to w, and what follows if follow is set.
func (c *Client) Logs(ctx context.Context, id string, lines int, follow bool, w io.Writer) error {
	resp, err := c.request(ctx, http.MethodGet, "/containers/"+id+"/logs", url.Values{
		"stdout": {"true"}, "stderr": {"true"}, "tail": {strconv.Itoa(lines)}, "follow": {strconv.FormatBool(follow)},
	}, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return Demultiplex(w, resp.Body)
}

// LogLine is a line that a container wrote.
type LogLine struct {
	Time time.Time
	Text string // without the newline; the rest of one above maxLine is lost
}

const maxLine = 64 << 10

// Follow calls f for each line that a container wrote at or after since, and
// goes on until the container ends.
func (c *Client) Follow(ctx context.Context, id string, since time.Time, f func(LogLine)) error {
	q := url.Values{"stdout": {"true"}, "stderr": {"true"}, "timestamps": {"true"}, "follow": {"true"}}
	if !since.IsZero() {
		q.Set("since", fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()))
	}
	resp, err := c.request(ctx, http.MethodGet, "/containers/"+id+"/logs", q, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return readLines(resp.Body, f)
}

// readLines takes a log apart. Docker sends each line in a frame of its own,
// and a long line in several, each with the time before it. Only the last of
// them ends with a newline. Lines of the two streams may be mixed.
func readLines(r io.Reader, f func(LogLine)) error {
	in := bufio.NewReader(r)
	var parts [3]*LogLine
	var header [8]byte
	for {
		if _, err := io.ReadFull(in, header[:]); errors.Is(err, io.EOF) {
			for _, p := range parts { // the container ended in the middle of a line
				if p != nil {
					f(*p)
				}
			}
			return nil
		} else if err != nil {
			return err
		}
		size := binary.BigEndian.Uint32(header[4:])
		if header[0] > 2 || size > 1<<20 {
			return errors.New("the log that Docker sent makes no sense")
		}
		frame := make([]byte, size)
		if _, err := io.ReadFull(in, frame); err != nil {
			return err
		}
		stamp, text, _ := strings.Cut(string(frame), " ")
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			return fmt.Errorf("the log that Docker sent has no times: %w", err)
		}
		p := parts[header[0]]
		if p == nil {
			p = &LogLine{Time: at}
			parts[header[0]] = p
		}
		text, whole := strings.CutSuffix(text, "\n")
		p.Text += text[:min(len(text), maxLine-len(p.Text))]
		if whole {
			p.Text = strings.TrimSuffix(p.Text, "\r")
			f(*p)
			parts[header[0]] = nil
		}
	}
}

// Network is a network that exists.
type Network struct {
	ID     string `json:"Id"`
	Name   string
	Labels map[string]string
}

// NetworkConfig is the body of a network create request.
type NetworkConfig struct {
	Name    string
	Driver  string
	IPAM    *IPAM             `json:",omitempty"`
	Options map[string]string `json:",omitempty"`
	Labels  map[string]string
}

// IPAM is a network's addressing.
type IPAM struct{ Config []IPAMConfig }

// IPAMConfig is one address range.
type IPAMConfig struct {
	Subnet  string `json:",omitempty"`
	Gateway string `json:",omitempty"`
}

// Networks lists the networks with a label.
func (c *Client) Networks(ctx context.Context, label string) ([]Network, error) {
	var out []Network
	return out, c.do(ctx, http.MethodGet, "/networks", filter("label", label), nil, &out)
}

// CreateNetwork makes a network.
func (c *Client) CreateNetwork(ctx context.Context, cfg *NetworkConfig) error {
	return c.do(ctx, http.MethodPost, "/networks/create", nil, cfg, nil)
}

// RemoveNetwork removes a network.
func (c *Client) RemoveNetwork(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, "/networks/"+id, nil, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// Volume is a volume that exists, or is to.
type Volume struct {
	Name   string
	Driver string // "local" if not set
	Labels map[string]string
	// Options are the driver's: for a local volume, what mount(8) is given.
	Options map[string]string
}

// Volumes lists the volumes with a label.
func (c *Client) Volumes(ctx context.Context, label string) ([]Volume, error) {
	var out struct{ Volumes []Volume }
	return out.Volumes, c.do(ctx, http.MethodGet, "/volumes", filter("label", label), nil, &out)
}

// CreateVolume makes a volume as v says, or returns the one that has the
// name already, whatever it was made with.
func (c *Client) CreateVolume(ctx context.Context, v Volume) (Volume, error) {
	var out Volume
	in := map[string]any{"Name": v.Name, "Labels": v.Labels}
	if v.Driver != "" {
		in["Driver"] = v.Driver
	}
	if len(v.Options) > 0 {
		in["DriverOpts"] = v.Options
	}
	if err := c.do(ctx, http.MethodPost, "/volumes/create", nil, in, nil); err != nil {
		return out, err
	}
	// After a restart of Docker, the answer above lacks the labels of a volume
	// that was there before.
	return out, c.do(ctx, http.MethodGet, "/volumes/"+url.PathEscape(v.Name), nil, nil, &out)
}

// RemoveVolume removes a volume.
func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	err := c.do(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name), nil, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// Event is something that happened to a container.
type Event struct {
	Action string // as Docker calls it; for exec_create the command follows
	ID     string
}

// Watch calls f whenever a container with the label starts or ends, until the
// connection breaks.
func (c *Client) Watch(ctx context.Context, label string, f func(Event)) error {
	q := filter("type", "container", "label", label, "event", "die", "event", "start", "event", "destroy",
		"event", "kill", "event", "pause", "event", "unpause", "event", "rename", "event", "update",
		"event", "exec_create", "event", "extract-to-dir")
	resp, err := c.request(ctx, http.MethodGet, "/events", q, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	f(Event{}) // anything missed until now
	dec := json.NewDecoder(resp.Body)
	for {
		var ev struct {
			Action string
			Actor  struct{ ID string }
		}
		if err := dec.Decode(&ev); err != nil {
			return err
		}
		f(Event{Action: ev.Action, ID: ev.Actor.ID})
	}
}
