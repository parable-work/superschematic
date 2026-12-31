package pysdkgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/loader"
)

const timeoutsService = "fixture-timeouts-api"

// writeServiceSDK writes the Python SDK of a service of fixturesDir into dir,
// its API as edit leaves it.
func writeServiceSDK(t *testing.T, service, dir string, edit func(*apigen.APIOutput)) *SDKOutput {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: service, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	if edit != nil {
		edit(apiOutput)
	}
	sdkOutput, err := Generate(apiOutput, "", "", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDK(sdkOutput, dir); err != nil {
		t.Fatalf("WriteSDK: %v", err)
	}
	return sdkOutput
}

// TestTheSDKWaitsAsLongAsTheOperationWorks runs timeoutsProbe with the Python
// SDK of fixture-timeouts-api, whose operations have a @timeout of 10 seconds
// to ten minutes. An attempt of a call takes at most the timeout_seconds of
// the call, else that of ClientConfig, else five seconds more than the
// @timeout when that is more than 30, else 30 seconds. It holds for the whole
// attempt, however slowly the answer comes, and for a stream until its
// headers.
func TestTheSDKWaitsAsLongAsTheOperationWorks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Python run in -short mode")
	}
	dir := filepath.Join(t.TempDir(), "sdk")
	sdkOutput := writeServiceSDK(t, timeoutsService, dir, nil)
	python, err := findCompatiblePython()
	if err != nil {
		t.Skipf("no compatible python: %v", err)
	}
	probe := exec.Command(python, "-c", fmt.Sprintf(timeoutsProbe, dir, sdkOutput.PackageName, sdkOutput.SDKClassName))
	if out, err := probe.CombinedOutput(); err != nil {
		t.Fatalf("Python SDK probe failed: %v\n%s", err, out)
	}
}

// TestEveryRequestCarriesTheTimeoutOfItsOperation gives each operation of
// APIs with uploads, downloads, streams, pages and argument bodies a @timeout
// of two minutes, and holds each request their methods send to carry it.
func TestEveryRequestCarriesTheTimeoutOfItsOperation(t *testing.T) {
	seconds := 120
	request := regexp.MustCompile(`self\._client\.request(?:_multipart)?\(`)
	timeout := regexp.MustCompile(`operation_timeout_seconds=125,`)
	for _, service := range []string{filesService, streamService, "fixture-paged-api", "fixture-nested-arrays-api"} {
		t.Run(service, func(t *testing.T) {
			dir := t.TempDir()
			operations := 0
			sdkOutput := writeServiceSDK(t, service, dir, func(apiOutput *apigen.APIOutput) {
				operations = len(apiOutput.Endpoints)
				for i := range apiOutput.Endpoints {
					apiOutput.Endpoints[i].Timeout = &seconds
				}
			})
			files, err := filepath.Glob(filepath.Join(dir, sdkOutput.PackageName, "namespaces", "*.py"))
			if err != nil {
				t.Fatal(err)
			}
			requests, timeouts := 0, 0
			for _, file := range files {
				source, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				requests += len(request.FindAll(source, -1))
				timeouts += len(timeout.FindAll(source, -1))
			}
			if requests < operations || timeouts != requests {
				t.Errorf("%d of %d requests of %d operations carry their timeout", timeouts, requests, operations)
			}
		})
	}
}

// timeoutsProbe is formatted with the SDK directory, package and class.
const timeoutsProbe = `
import json
import signal
import socket
import sys
import threading
import time
from unittest.mock import patch
from urllib import error, request

sys.path.insert(0, %[1]q)
sdk_package = __import__(%[2]q)
SDK = getattr(sdk_package, %[3]q)
ClientConfig, RequestTimeoutError = sdk_package.ClientConfig, sdk_package.RequestTimeoutError

SCENE = json.dumps({"data": {"id": "s-1", "name": "harbour", "frames": 3}, "meta": {"requestId": "req-1"}}).encode()
INPUT = {"name": "harbour", "frames": 3}
FILES = {"textures": sdk_package.FilePart("textures.zip", b"PK", "application/zip")}

# Each call and how many seconds an attempt of it may take.
CALLS = [
    ("get_scene, no @timeout", 30, lambda sdk, **kw: sdk.scenes.get_scene("s-1", **kw)),
    ("estimate_scene, 25 seconds", 30, lambda sdk, **kw: sdk.scenes.estimate_scene("s-1", **kw)),
    ("preview_scene, 28 seconds", 33, lambda sdk, **kw: sdk.scenes.preview_scene("s-1", **kw)),
    ("render_scene, 120 seconds", 125, lambda sdk, **kw: sdk.scenes.render_scene(INPUT, **kw)),
    ("upload_textures, 600 seconds", 605, lambda sdk, **kw: sdk.scenes.upload_textures("s-1", {}, FILES, **kw)),
    ("download_film, 120 seconds", 125, lambda sdk, **kw: sdk.scenes.download_film("s-1", **kw)),
    ("stream_frames, 120 seconds", 125, lambda sdk, **kw: sdk.scenes.stream_frames("s-1", **kw)),
    ("list_machines, the 60 seconds of its class", 65, lambda sdk, **kw: sdk.farm.list_machines(**kw)),
    ("restart_machine, 10 seconds in place of its class's", 30, lambda sdk, **kw: sdk.farm.restart_machine("m-1", **kw)),
]


def timeouts(config, call, **kw):
    """The timeouts of the attempts of a call. A program that replaced urlopen
    is asked in its place."""
    asked = []

    def refuse(req, timeout):
        asked.append(round(timeout))
        raise error.URLError("refused")

    sdk = SDK(ClientConfig(base_url="http://api.invalid", max_network_retries=0, **config))
    attempts = sdk_package.client._Attempt
    with patch.object(sdk_package.client.request, "urlopen", refuse), patch.object(sdk_package.client, "_Attempt", wraps=attempts) as attempt:
        try:
            call(sdk, **kw)
        except sdk_package.NetworkError:
            pass
        else:
            raise AssertionError("the call had an answer")
    assert [c.args[1] for c in attempt.call_args_list] == asked, (attempt.call_args_list, asked)
    return asked


for name, seconds, call in CALLS:
    assert timeouts({}, call) == [seconds], name
    assert timeouts({"timeout_seconds": 2}, call) == [2], name
    assert timeouts({"timeout_seconds": 900}, call) == [900], name
    assert timeouts({}, call, timeout_seconds=3) == [3], name
    assert timeouts({"timeout_seconds": 2}, call, timeout_seconds=3) == [3], name


class Server:
    """Answers each connection with the next of answers, on a thread."""

    def __init__(self, *answers):
        self.listener = socket.create_server(("127.0.0.1", 0))
        self.answers, self.served, self.ended = list(answers), 0, threading.Event()
        threading.Thread(target=self.serve, daemon=True).start()

    def serve(self):
        while True:
            connection, _ = self.listener.accept()
            self.served += 1
            answer = self.answers.pop(0) if len(self.answers) > 1 else self.answers[0]
            threading.Thread(target=self.one, args=(connection, answer), daemon=True).start()

    def one(self, connection, answer):
        with connection:
            connection.recv(65536)
            try:
                answer(connection)
            except OSError:
                self.ended.set()

    def sdk(self, scheme="http", host="127.0.0.1", **config):
        return SDK(ClientConfig(base_url=f"{scheme}://{host}:{self.listener.getsockname()[1]}", **config))


def head(status, content_type, *more):
    return "\r\n".join([f"HTTP/1.1 {status}", f"Content-Type: {content_type}", "Connection: close", *more, "", ""]).encode()


def slowly(connection, data, pause=0.05):
    """Sends data a byte at a time."""
    for byte in data:
        connection.sendall(bytes([byte]))
        time.sleep(pause)


def nothing(connection):
    while connection.recv(1024):
        pass
    raise OSError("the client is gone")


def took(call):
    started = time.monotonic()
    try:
        call()
    except RequestTimeoutError as err:
        assert isinstance(err, TimeoutError) and isinstance(err, sdk_package.NetworkError), type(err).__mro__
        assert "within 0.4 seconds" in str(err), err
    else:
        raise AssertionError("the call had an answer")
    return time.monotonic() - started


ok = head("200 OK", "application/json") + SCENE
quick = {"timeout_seconds": 0.4}

# A socket's timeout would never end the slow ones: a byte comes every 50
# milliseconds. The server sees the end of each, and none is sent again.
for name, answer, call in (
    ("no answer", nothing, lambda sdk: sdk.scenes.get_scene("s-1")),
    ("a slow body", lambda c: (c.sendall(head("200 OK", "application/json")), slowly(c, SCENE * 9)), lambda sdk: sdk.scenes.get_scene("s-1")),
    ("a slow file", lambda c: (c.sendall(head("200 OK", "video/mp4")), slowly(c, b"f" * 900)), lambda sdk: sdk.scenes.download_film("s-1")),
    ("a slow refusal", lambda c: (c.sendall(head("422 Refused", "application/problem+json")), slowly(c, b" " * 900)), lambda sdk: sdk.scenes.get_scene("s-1")),
    ("a slow refusal of a stream", lambda c: (c.sendall(head("422 Refused", "application/problem+json")), slowly(c, b" " * 900)), lambda sdk: sdk.scenes.stream_frames("s-1")),
):
    server = Server(answer)
    seconds = took(lambda: call(server.sdk(**quick)))
    assert 0.4 <= seconds < 1.5, (name, seconds)
    assert server.ended.wait(3), f"{name}: the server still answers"
    assert server.served == 1, (name, server.served)

# So does one whose headers come slowly, whose request is not read, whose TLS
# never begins, and that another answer sends elsewhere.
HUGE = {"textures": sdk_package.FilePart("textures.zip", b"x" * 60_000_000, "application/zip")}
elsewhere = lambda c: (time.sleep(0.25), c.sendall(head("302 Elsewhere", "text/plain", "Location: /elsewhere", "Content-Length: 0")))
for name, answers, scheme, served, call in (
    ("slow headers", [lambda c: slowly(c, ok * 9)], "http", 1, lambda sdk: sdk.scenes.get_scene("s-1")),
    ("slow headers of a stream", [lambda c: slowly(c, ok * 9)], "http", 1, lambda sdk: sdk.scenes.stream_frames("s-1")),
    ("an upload that nobody reads", [lambda c: (time.sleep(1), nothing(c))], "http", 1, lambda sdk: sdk.scenes.upload_textures("s-1", {}, HUGE)),
    ("a handshake without an answer", [nothing], "https", 1, lambda sdk: sdk.scenes.get_scene("s-1")),
    ("an answer from elsewhere", [elsewhere, lambda c: (time.sleep(0.25), nothing(c))], "http", 2, lambda sdk: sdk.scenes.get_scene("s-1")),
):
    server = Server(*answers)
    seconds = took(lambda: call(server.sdk(scheme, **quick)))
    assert 0.4 <= seconds < 1.5, (name, seconds)
    assert server.ended.wait(3), f"{name}: the connection is still there"
    assert server.served == served, (name, server.served)

# Nothing ends the resolution of a name, and nothing is sent after a slow one.
resolve = socket.getaddrinfo


def slow_resolve(*args, **kw):
    time.sleep(0.8)
    return resolve(*args, **kw)


server = Server(lambda c: c.sendall(ok))
with patch.object(socket, "getaddrinfo", slow_resolve):
    assert took(lambda: server.sdk(**quick).scenes.render_scene(INPUT)) < 1.5
time.sleep(0.5)
assert server.served == 0, server.served

# A name that turns out unknown after the end is not looked up again, and an
# attempt looks a name up once.
lookups = []


def late_error(*args, **kw):
    lookups.append(1)
    if len(lookups) == 1:
        time.sleep(0.8)
        raise socket.gaierror(socket.EAI_AGAIN, "again")
    return resolve(*args, **kw)


with patch.object(socket, "getaddrinfo", late_error):
    assert took(lambda: server.sdk(**quick).scenes.get_scene("s-1")) < 1.5
    assert (len(lookups), server.served) == (1, 0), (lookups, server.served)
    assert server.sdk(**quick).scenes.get_scene("s-1")["id"] == "s-1"
assert (len(lookups), server.served) == (2, 1), (lookups, server.served)


def tries(found, first):
    """The tries of a call to a name with the addresses that found makes of the
    server's, as each address and its timeout. first ends the first try."""
    made = []

    class Tried(socket.socket):
        def connect(self, address):
            made.append((address, self.gettimeout()))
            if len(made) == 1:
                first(self.gettimeout())
            super().connect(address)

    def addresses(host, port, *args, **kw):
        return found(resolve("127.0.0.1", port, *args, **kw)[0])

    with patch.object(socket, "getaddrinfo", addresses), patch.object(socket, "socket", Tried):
        assert server.sdk(host="scenes.invalid", **quick).scenes.get_scene("s-1")["id"] == "s-1"
    return made


def dead(timeout):
    time.sleep(timeout)
    raise TimeoutError("timed out")


def refused(_timeout):
    raise ConnectionRefusedError("refused")


# The addresses of a name share the time: one that is dead leaves some for
# the next.
one, other = tries(lambda address: [address, address], dead)
assert 0.1 < one[1] <= 0.2 and 0.1 < other[1] <= 0.2, (one, other)

# Each is tried whole. One of IPv6 that a link alone has names the link.
link = lambda address: (socket.AF_INET6, *address[1:4], ("fe80::1", address[4][1], 0, 3))
one, other = tries(lambda address: [link(address), address], refused)
assert one[0] == ("fe80::1", other[0][1], 0, 3) and other[0][0] == "127.0.0.1", (one, other)


# The handlers of an installed opener are asked as urlopen asks them, and the
# timeout holds under them.
class Counting(request.HTTPHandler):
    opened = 0

    def http_open(self, req):
        Counting.opened += 1
        return super().http_open(req)


with patch.object(request, "_opener", request.build_opener(Counting)):
    assert server.sdk().scenes.get_scene("s-1")["id"] == "s-1"
    took(lambda: Server(lambda c: slowly(c, ok * 9)).sdk(**quick).scenes.get_scene("s-1"))
assert Counting.opened == 2, Counting.opened


# Connecting may take the whole time as well, and urlopen wraps that timeout.
connects = []


class Unreachable(socket.socket):
    def connect(self, address):
        connects.append(address)
        dead(self.gettimeout())


with patch.object(socket, "socket", Unreachable):
    assert 0.4 <= took(lambda: SDK(ClientConfig(base_url="http://127.0.0.1:9", **quick)).scenes.get_scene("s-1")) < 1.5
assert len(connects) == 1, connects


# The body of a stream takes as long as it takes, a pause longer than the
# timeout included.
def frames(connection):
    connection.sendall(head("200 OK", "application/octet-stream") + b"one,")
    time.sleep(0.8)
    slowly(connection, b"two")


with Server(frames).sdk(**quick).scenes.stream_frames("s-1") as stream:
    assert b"".join(stream) == b"one,two"


# Each attempt has the whole timeout, and the pause counts in none.
def late(answer):
    return lambda connection: (time.sleep(0.25), connection.sendall(answer))


server = Server(late(head("429 Slow down", "application/problem+json", "Retry-After: 1") + b"{}"), late(ok))
assert server.sdk(**quick).scenes.get_scene("s-1")["id"] == "s-1"
assert server.served == 2, server.served

# A call has no time at all with a timeout of nothing or less.
for seconds in (0, -1):
    try:
        server.sdk(timeout_seconds=seconds).scenes.render_scene(INPUT)
    except RequestTimeoutError:
        pass
    else:
        raise AssertionError(f"the call had an answer within {seconds} seconds")


# A caller that is interrupted ends its request.
class Interrupted(Exception):
    pass


def interrupt(*_args):
    raise Interrupted


server = Server(nothing)
signal.signal(signal.SIGALRM, interrupt)
signal.setitimer(signal.ITIMER_REAL, 0.3)
started = time.monotonic()
try:
    server.sdk().scenes.render_scene(INPUT)
except Interrupted:
    assert time.monotonic() - started < 1.5, "the call did not end with its caller"
    assert server.ended.wait(3), "the connection is still there"
else:
    raise AssertionError("the call had an answer")
`
