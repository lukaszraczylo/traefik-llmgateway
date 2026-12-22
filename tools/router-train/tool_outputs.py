"""Record real tool outputs with their exit codes for the router's tool-failure rule.

Every output comes from a command that this script runs in a temporary directory.
The label is the exit code: non-zero means failed, except a grep or rg search that
finds nothing. A piped case takes the exit code of its first command. No person or
model assigns a label. The network is used on localhost only.

Run from the repository root:
    python3 tools/router-train/tool_outputs.py testdata/tool_outputs.json
"""

import getpass
import hashlib
import http.server
import json
import os
import platform
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import threading

EDGE = 2048
REPO = os.getcwd()

GOOD_GO = (
    'package m\n\nimport "errors"\n\n// ErrX is returned on a bad input.\n'
    'var ErrX = errors.New("error: bad input, FAIL fast")\n\n'
    "func Add(a, b int) int { return a + b }\n"
)
PY_SRC = (
    'class ConfigException(Exception):\n    """Raised on error: a bad config."""\n'
    "\n\ndef load(path):\n    try:\n        return open(path).read()\n"
    '    except OSError as err:\n        raise ConfigException(f"error: {err}")\n'
)
JS_SRC = (
    "export class HttpError extends Error {}\n\nexport function check(res) {\n"
    '  if (!res.ok) throw new HttpError("request failed: " + res.status);\n'
    '  console.error("FAIL: not ok");\n}\n'
)
DOC_STATUS = (
    "# Status\n\nValues: PASS, FAIL, SKIP. An Exception is logged with its Traceback.\n"
)
DOC_TROUBLE = (
    "# Troubleshooting\n\nIf you see `command not found`, add the tool to PATH.\n"
    "If the log says error: permission denied, check the file mode.\n"
    "A panic: message means a bug.\n"
)
DOC_BLOCK = "# Common errors\n\n```\nerror: failed to push some refs\nfatal: not a git repository\n```\n"
DOC_LOG = (
    "Release notes\n- fix: the SyntaxError on start\n- fix: tests FAIL on a slow disk\n"
)


def put(root, rel, text, mode=None):
    path = os.path.join(root, rel)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w") as f:
        f.write(text)
    if mode is not None:
        os.chmod(path, mode)
    return path


class Recorder:
    def __init__(self, work):
        self.work = work
        self.rows = []
        self.env = dict(
            os.environ,
            LC_ALL="C",
            LANG="C",
            HOME=os.path.join(work, "home"),
            GOWORK="off",
            GOPROXY="off",
            GOFLAGS="",
            GOTOOLCHAIN="local",
            NO_COLOR="1",
            PYTHONDONTWRITEBYTECODE="1",
            GIT_CONFIG_NOSYSTEM="1",
            GIT_AUTHOR_NAME="dev",
            GIT_AUTHOR_EMAIL="dev@example.invalid",
            GIT_COMMITTER_NAME="dev",
            GIT_COMMITTER_EMAIL="dev@example.invalid",
            GIT_AUTHOR_DATE="2026-01-02T03:04:05Z",
            GIT_COMMITTER_DATE="2026-01-02T03:04:05Z",
        )
        # The go caches must not move with HOME.
        for name in ("GOCACHE", "GOMODCACHE", "GOPATH"):
            self.env[name] = subprocess.check_output(
                ["go", "env", name], text=True
            ).strip()

    def scrub(self, text):
        swaps = [
            (os.path.realpath(self.work), "/tmp/work"),
            (self.work, "/tmp/work"),
            (REPO, "/src/app"),
            (
                subprocess.check_output(["go", "env", "GOROOT"], text=True).strip(),
                "/usr/local/go",
            ),
            (os.path.realpath(sys.base_prefix), "/usr"),
            (sys.base_prefix, "/usr"),
            (os.path.expanduser("~"), "/home/user"),
            (platform.node(), "host"),
            (getpass.getuser(), "user"),
        ]
        for old, new in swaps:
            if old:
                text = text.replace(old, new)
        return re.sub(
            r"/(?:opt/homebrew|private/var|var/folders)/[^\s:'\"()]*/",
            "/usr/lib/",
            text,
        )

    def add(self, family, cmd, cwd=".", search=False, piped=False):
        script = cmd + ('\nexit "${PIPESTATUS[0]}"' if piped else "")
        done = subprocess.run(
            ["bash", "-c", script],
            check=False,
            cwd=os.path.join(self.work, cwd),
            env=self.env,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            timeout=120,
        )
        out = self.scrub(done.stdout.decode("utf-8", "replace"))
        raw = out.encode()
        if len(raw) > 2 * EDGE:
            out = (raw[:EDGE] + b"\n" + raw[-EDGE:]).decode("utf-8", "ignore")
        failed = done.returncode != 0 and not (search and done.returncode == 1)
        # The split is fixed by the family name, before any rule exists.
        part = "dev" if hashlib.sha256(family.encode()).digest()[0] % 2 == 0 else "held"
        self.rows.append(
            {
                "family": family,
                "part": part,
                "command": self.scrub(cmd),
                "exit": done.returncode,
                "failed": failed,
                "piped": piped,
                "output": out,
            }
        )


def fixtures(w):
    put(w, "home/.keep", "")
    put(w, "src/good.go", GOOD_GO)
    put(w, "src/app.py", PY_SRC)
    put(w, "src/http.js", JS_SRC)
    put(w, "docs/status.md", DOC_STATUS)
    put(w, "docs/trouble.md", DOC_TROUBLE)
    put(w, "docs/errors.md", DOC_BLOCK)
    put(w, "docs/notes.txt", DOC_LOG)
    mod = "module m\n\ngo 1.22\n"
    put(w, "gook/go.mod", mod)
    put(w, "gook/m.go", GOOD_GO)
    put(
        w,
        "gook/m_test.go",
        'package m\n\nimport "testing"\n\nfunc TestAdd(t *testing.T) {\n'
        '\tt.Log("error: expected on FAIL path")\n\tif Add(1, 2) != 3 {\n'
        '\t\tt.Fatal("bad")\n\t}\n}\n',
    )
    broken = {
        "undef": "package m\n\nfunc F() int { return missing }\n",
        "types": 'package m\n\nfunc F() int { return "x" }\n',
        "syntax": "package m\n\nfunc F( {\n",
        "unused": 'package m\n\nimport "os"\n\nfunc F() {}\n',
        "nomod": 'package m\n\nimport "example.invalid/x"\n\nvar _ = x.Y\n',
    }
    for name, text in broken.items():
        put(w, f"gobad_{name}/go.mod", mod)
        put(w, f"gobad_{name}/m.go", text)
    put(w, "govet/go.mod", mod)
    put(
        w,
        "govet/m.go",
        'package m\n\nimport "fmt"\n\nfunc F() { fmt.Printf("%d\\n", "x") }\n',
    )
    tests = {
        "assert": 'func TestX(t *testing.T) { t.Errorf("got %d, want %d", 1, 2) }',
        "panic": 'func TestX(t *testing.T) { var m map[string]int; m["a"] = 1 }',
        "slow": "func TestX(t *testing.T) { select {} }",
        "fatal": 'func TestX(t *testing.T) { t.Fatal("boom") }',
    }
    for name, body in tests.items():
        put(w, f"gotest_{name}/go.mod", mod)
        put(
            w,
            f"gotest_{name}/m_test.go",
            'package m\n\nimport "testing"\n\n' + body + "\n",
        )
    put(
        w,
        "py/ok.py",
        'print("error: 0 found")\nprint("Exception handlers: 3")\nprint("FAIL count = 0")\n',
    )
    put(
        w,
        "py/json_ok.py",
        'import json\nprint(json.dumps({"ok": True, "error": None, "errors": []}, indent=2))\n',
    )
    put(
        w,
        "py/json_err.py",
        'import json\nprint(json.dumps({"status": "done", "last_error": "error: retried once"}))\n',
    )
    put(
        w,
        "py/logs.py",
        'import logging\nlogging.basicConfig(format="%(levelname)s %(message)s")\n'
        'logging.warning("retry after error: timeout")\nprint("done")\n',
    )
    put(w, "py/key.py", 'd = {}\nprint(d["x"])\n')
    put(
        w,
        "py/custom.py",
        'class BadThing(Exception):\n    pass\n\n\nraise BadThing("no")\n',
    )
    put(w, "py/syn.py", "def f(:\n    pass\n")
    put(w, "py/imp.py", "import not_a_real_module\n")
    put(w, "py/exit.py", 'import sys\nsys.exit("config is missing")\n')
    put(
        w,
        "py/args.py",
        'import argparse\np = argparse.ArgumentParser(prog="args")\n'
        'p.add_argument("--name", required=True)\np.parse_args()\n',
    )
    put(w, "py/deep.py", "def f(n):\n    return f(n + 1)\n\n\nf(0)\n")
    put(
        w,
        "js/ok.js",
        'console.log("error: none");\nconsole.log(JSON.stringify({error: null, failed: 0}));\n',
    )
    put(
        w,
        "js/warn.js",
        'console.error("Warning: Exception path not covered");\nconsole.log("ok");\n',
    )
    put(w, "js/throw.js", 'throw new Error("boom");\n')
    put(w, "js/type.js", "const x = null;\nx.y();\n")
    put(w, "js/syn.js", "const = ;\n")
    put(w, "js/mod.js", 'require("not-a-real-module");\n')
    put(w, "js/exit.js", 'console.log("validation did not pass");\nprocess.exit(2);\n')
    put(w, "js/reject.js", 'Promise.reject(new TypeError("nope"));\n')
    put(
        w,
        "pytok/test_ok.py",
        "def test_a():\n    assert 1 + 1 == 2\n\n\ndef test_error_path():\n    assert True\n",
    )
    put(
        w,
        "pytbad/test_bad.py",
        "def test_a():\n    assert 1 + 1 == 3\n\n\ndef test_b():\n    assert True\n",
    )
    put(
        w,
        "pyterr/test_imp.py",
        "import not_a_real_module\n\n\ndef test_a():\n    pass\n",
    )
    put(
        w,
        "utok/test_u.py",
        "import unittest\n\n\nclass T(unittest.TestCase):\n    def test_error(self):\n"
        '        print("error: handled")\n        self.assertEqual(1, 1)\n',
    )
    put(
        w,
        "utbad/test_u.py",
        "import unittest\n\n\nclass T(unittest.TestCase):\n    def test_a(self):\n        self.assertEqual(1, 2)\n",
    )
    put(
        w,
        "uterr/test_u.py",
        "import unittest\n\n\nclass T(unittest.TestCase):\n    def test_a(self):\n        raise KeyError('x')\n",
    )
    put(w, "ts/ok.ts", "export const n: number = 1;\n")
    put(w, "ts/bad.ts", 'export const n: number = "x";\n')
    put(w, "ts/name.ts", "export const n = missing + 1;\n")
    put(
        w,
        "mk/Makefile",
        'ok:\n\t@echo "FAIL count: 0"\nfail:\n\t@false\ncmd:\n\t@no-such-tool\nmsg:\n'
        '\t@echo "lint did not pass"; exit 1\nquiet:\n\t@true\n',
    )
    put(w, "perm/secret.txt", "x\n", 0o000)
    put(w, "perm/run.sh", "#!/bin/sh\necho hi\n", 0o644)
    put(w, "perm/ro/file", "x\n")
    os.chmod(os.path.join(w, "perm/ro"), 0o500)
    os.makedirs(os.path.join(w, "perm/closed"))
    os.chmod(os.path.join(w, "perm/closed"), 0o000)


def git_repo(r):
    w = r.work
    repo = os.path.join(w, "repo")
    os.makedirs(repo)

    def git(*args):
        subprocess.run(
            ["git", *args], cwd=repo, env=r.env, check=True, capture_output=True
        )

    git("init", "-q", "-b", "main")
    put(repo, "a.txt", "one\n")
    git("add", "a.txt")
    git("commit", "-qm", "feat: add a")
    for i, subject in enumerate(
        [
            "fix: handle error: nil map",
            "test: FAIL fast on Exception",
            "docs: explain fatal: errors",
            "fix: command not found in CI",
        ]
    ):
        put(repo, f"f{i}.go", GOOD_GO)
        git("add", f"f{i}.go")
        git("commit", "-qm", subject)
    git("checkout", "-qb", "side")
    put(repo, "a.txt", "side\n")
    git("commit", "-qam", "side change")
    git("checkout", "-qb", "clean", "main")
    put(repo, "c.txt", "c\n")
    git("add", "c.txt")
    git("commit", "-qm", "clean change")
    git("checkout", "-q", "main")
    put(repo, "a.txt", "main\n")
    git("commit", "-qam", "main change")


class Quiet(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = (
            b'{"error":null,"message":"FAIL rate 0"}'
            if self.path == "/json"
            else b"error: none\n"
        )
        self.send_response(404 if self.path == "/missing" else 200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


def run(r):
    a = r.add
    go_src = REPO
    for pat in ["'error:'", "'Exception'", "'FAIL'", "'panic:'"]:
        a("grep", f"grep -rn {pat} src docs", search=True)
    a("grep", "grep -n 'error:' src/app.py", search=True)
    a("grep", f"grep -n 'fmt.Errorf' '{go_src}/failover.go' | head -20", search=True)
    a("grep", "grep -rn 'zzz_nothing' src", search=True)
    a("grep", "grep 'zzz_nothing' docs/status.md", search=True)
    a("grep", "grep -c 'zzz_nothing' src/app.py", search=True)
    a("grep", "grep foo no_such_file.txt", search=True)
    a("grep", "grep '[' src/app.py", search=True)
    a("grep", "grep -r foo perm/closed", search=True)

    for pat in ["'error'", "'Exception'", "'FAIL'", "'not found'", "'fatal:'"]:
        a("rg", f"rg -n {pat} src docs", search=True)
    a("rg", f"rg -n 'errModelDenied' '{go_src}' -g '*.go' | head -30", search=True)
    a("rg", "rg -n 'zzz_nothing' src", search=True)
    a("rg", "rg -n '(' src", search=True)
    a("rg", "rg foo no_such_dir", search=True)
    a("rg", "rg --no-such-flag x src", search=True)

    for args in [
        "--oneline",
        "--oneline --all",
        "-3",
        "--stat -2",
        "--grep=error --oneline",
        "-p -1 --format=%s HEAD~1",
    ]:
        a("gitlog", f"git log {args}", cwd="repo")
    for args in ["no-such-branch", "HEAD~99", "--no-such-flag"]:
        a("gitlog", f"git log {args}", cwd="repo")

    for args in ["HEAD", "HEAD~1", "HEAD~2 --stat", "HEAD~3", "side"]:
        a("gitshow", f"git show {args}", cwd="repo")
    for args in ["deadbeef", "HEAD:no/such/file", "no-such-ref"]:
        a("gitshow", f"git show {args}", cwd="repo")

    a("gitops", "git status", cwd="repo")
    a("gitops", "git branch -a", cwd="repo")
    a("gitops", "git diff HEAD~2 --stat", cwd="repo")
    a("gitops", "git checkout no-such-branch", cwd="repo")
    a("gitops", "git push", cwd="repo")
    a("gitops", "git commit -m nothing", cwd="repo")
    a("gitops", "git add no-such-file", cwd="repo")
    a("gitops", "git status", cwd="src")
    a("gitops", "git branch -d side", cwd="repo")
    a("gitops", "git frobnicate", cwd="repo")

    a("gitmerge", "git merge side", cwd="repo")
    a("gitmerge", "git status", cwd="repo")
    a("gitmerge", "git merge side", cwd="repo")
    a("gitmerge", "git merge --abort && git merge --no-edit clean", cwd="repo")
    a("gitmerge", "git cherry-pick side", cwd="repo")
    a("gitmerge", "git cherry-pick --abort && git rebase main side", cwd="repo")
    a(
        "gitmerge",
        "git rebase --abort && git checkout -q main && git merge --no-edit clean",
        cwd="repo",
    )
    a("gitmerge", "printf 'junk\\n' | git apply", cwd="repo")

    for f in ["src/good.go", "src/app.py", "src/http.js"]:
        a("catsource", f"cat {f}")
    for f in [
        "errors.go",
        "failover.go",
        "resp.go",
        "retry.go",
        "secrets.go",
        "sse.go",
    ]:
        a("catsource", f"cat '{go_src}/{f}'")
    for f in ["status.md", "trouble.md", "errors.md", "notes.txt"]:
        a("catdocs", f"cat docs/{f}")
    a("catdocs", f"head -80 '{go_src}/README.md'")
    a("catdocs", f"grep -n -A3 'Troubleshoot\\|error' '{go_src}/README.md' | head -40")

    for d in ["gook"]:
        a("gobuild", "go build ./...", cwd=d)
        a("gobuild", "go build -v ./...", cwd=d)
        a("gobuild", "go list ./...", cwd=d)
    for d in ["undef", "types", "syntax", "unused", "nomod"]:
        a("gobuild", "go build ./...", cwd=f"gobad_{d}")

    a("govet", "go vet ./...", cwd="gook")
    a("govet", "go vet -v ./...", cwd="gook")
    a("govet", "gofmt -l .", cwd="gook")
    for d in ["govet", "gobad_undef", "gobad_types", "gobad_syntax"]:
        a("govet", "go vet ./...", cwd=d)

    for flags in ["", "-v", "-count=1 -cover", "-run Nothing -v"]:
        a("gotest", f"go test {flags} ./...", cwd="gook")
    for d in ["assert", "panic", "fatal"]:
        a("gotest", "go test ./...", cwd=f"gotest_{d}")
        a("gotest", "go test -v ./...", cwd=f"gotest_{d}")
    a("gotest", "go test -timeout 2s ./...", cwd="gotest_slow")
    a("gotest", "go test ./...", cwd="gobad_types")

    for f in ["ok", "json_ok", "json_err", "logs"]:
        a("python", f"python3 {f}.py", cwd="py")
    for f in ["key", "custom", "syn", "imp", "exit", "args", "deep"]:
        a("python", f"python3 {f}.py", cwd="py")
    a("python", "python3 no_such.py", cwd="py")

    for f in ["ok", "warn"]:
        a("node", f"node {f}.js", cwd="js")
    a("node", "node --version", cwd="js")
    a("node", "node -p '({error: \"none\"})'", cwd="js")
    for f in ["throw", "type", "syn", "mod", "exit", "reject", "no_such"]:
        a("node", f"node {f}.js", cwd="js")

    for d in ["pytok", "pytbad", "pyterr"]:
        for flags in ["", "-q", "-v"]:
            a("pytest", f"pytest -p no:cacheprovider {flags}", cwd=d)
    a("pytest", "pytest -p no:cacheprovider no_such_test.py", cwd="pytok")

    for d in ["utok", "utbad", "uterr"]:
        a("unittest", "python3 -m unittest", cwd=d)
        a("unittest", "python3 -m unittest -v", cwd=d)

    for cmd in [
        "frobnicate --help",
        "sh -c 'gradle test'",
        "./no-such-binary",
        "kubectl-nope get pods",
        "cd src && nosuchtool -v",
        "env no-such-program",
    ]:
        a("missingcmd", cmd)
    a("missingcmd", "command -v bash")
    a("missingcmd", "command -v go git")

    for cmd in [
        "cat no/such/file",
        "ls no_such_dir",
        "cp nothing src/",
        "rm nothing.txt",
        "head -5 missing.log",
        "cd /nonexistent/dir",
        "wc -l gone.txt",
        "mv gone there",
        "find no_dir -name x",
        "source ./no_env",
    ]:
        a("missingfile", cmd)
    for cmd in [
        "ls src",
        "wc -l src/app.py",
        "find . -name '*.md'",
        "stat -f %z src/good.go",
        "mkdir -p out && ls -a out",
        "du -sh docs",
    ]:
        a("shellok", cmd)

    for cmd in [
        "cat perm/secret.txt",
        "ls perm/closed",
        "./perm/run.sh",
        "touch perm/ro/new",
        "rm -f perm/ro/file",
        "cp src/app.py perm/ro/",
        "echo x > perm/secret.txt",
        "mkdir perm/ro/sub",
    ]:
        a("permission", cmd)

    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Quiet)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    port = server.server_address[1]
    probe = socket.socket()
    probe.bind(("127.0.0.1", 0))
    closed = probe.getsockname()[1]
    probe.close()
    for path in ["/", "/json"]:
        a("network", f"curl -sS http://127.0.0.1:{port}{path}")
    a("network", f"curl -sS -i http://127.0.0.1:{port}/")
    a("network", f"curl -sS -f http://127.0.0.1:{port}/missing")
    a("network", f"curl -sS http://127.0.0.1:{closed}/")
    a("network", f"curl -v http://127.0.0.1:{closed}/health")
    a(
        "network",
        f"python3 -c \"import socket; socket.create_connection(('127.0.0.1', {closed}))\"",
    )
    a(
        "network",
        f"python3 -c \"import urllib.request as u; u.urlopen('http://127.0.0.1:{closed}')\"",
    )
    a("network", f"nc -vz 127.0.0.1 {closed}")
    a("network", f"git ls-remote http://127.0.0.1:{closed}/x.git")

    for cmd in [
        "echo '{\"error\": null}' | jq .",
        'echo \'{"error": "FAIL"}\' | jq -r .error',
        "jq -n '{errors: [], failed: 0}'",
        "echo '{\"Exception\": 1}' | python3 -m json.tool",
    ]:
        a("json", cmd)
    for cmd in [
        "echo '{bad' | jq .",
        "echo '{bad' | python3 -m json.tool",
        "jq .x no_such.json",
        "echo '1' | jq '.['",
    ]:
        a("json", cmd)

    for target in ["ok", "quiet", "fail", "cmd", "msg", "nothing"]:
        a("make", f"make {target}", cwd="mk")
    a("make", "make -n ok", cwd="mk")

    tsc = os.path.join(REPO, "webui/node_modules/.bin/tsc")
    opts = "--noEmit --strict --ignoreConfig"
    a("tsc", f"'{tsc}' {opts} ok.ts", cwd="ts")
    a("tsc", f"'{tsc}' --version", cwd="ts")
    a("tsc", f"'{tsc}' {opts} --listFilesOnly ok.ts | tail -3", cwd="ts")
    for f in ["bad", "name"]:
        a("tsc", f"'{tsc}' {opts} {f}.ts", cwd="ts")
        a("tsc", f"'{tsc}' {opts} --pretty false {f}.ts", cwd="ts")
    a("tsc", f"'{tsc}' {opts} no_such.ts", cwd="ts")

    for cmd, cwd in [
        ("go test ./... 2>&1 | tail -20", "gotest_assert"),
        ("go test -v ./... 2>&1 | head -40", "gotest_panic"),
        ("go build ./... 2>&1 | head -5", "gobad_types"),
        ("pytest -p no:cacheprovider 2>&1 | tail -15", "pytbad"),
        ("python3 -m unittest 2>&1 | tail -8", "utbad"),
        ("python3 key.py 2>&1 | cat", "py"),
        ("node throw.js 2>&1 | head -30", "js"),
        ("make fail 2>&1 | tail -3", "mk"),
        ("cat no/such/file 2>&1 | head -3", "."),
        ("go test -v ./... 2>&1 | tail -20", "gook"),
        ("pytest -p no:cacheprovider 2>&1 | tail -5", "pytok"),
        ("grep -rn 'error:' src 2>&1 | head -5", "."),
        ("git log --oneline 2>&1 | head -30", "repo"),
    ]:
        a("piped", cmd, cwd=cwd, piped=True)

    for cmd in [
        "test -f no_such",
        "false",
        "diff src/app.py src/app.py",
        "diff docs/status.md docs/notes.txt",
        "sh -c 'echo ${UNSET:?is required}'",
        "bash -uc 'echo $NOPE'",
        "sh -c 'if then'",
        "kill -0 999999",
        "sleep x",
        "ls --no-such-flag",
    ]:
        a("shellfail", cmd)
    server.shutdown()


def main():
    out_path = os.path.abspath(sys.argv[1])
    work = tempfile.mkdtemp(prefix="tooloutputs-")
    try:
        r = Recorder(work)
        fixtures(work)
        git_repo(r)
        run(r)
        with open(out_path, "w") as f:
            json.dump(r.rows, f, indent=1)
            f.write("\n")
    finally:
        subprocess.run(["chmod", "-R", "u+rwX", work], check=False)
        shutil.rmtree(work)
    for part in ("dev", "held"):
        rows = [x for x in r.rows if x["part"] == part]
        fams = sorted({x["family"] for x in rows})
        print(
            f"{part}: {len(rows)} outputs, {sum(x['failed'] for x in rows)} failed, families: {' '.join(fams)}"
        )
    print(f"total: {len(r.rows)}, failed: {sum(x['failed'] for x in r.rows)}")


if __name__ == "__main__":
    main()
