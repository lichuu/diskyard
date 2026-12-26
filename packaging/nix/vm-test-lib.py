# Shared by the VM tests: Diskyard's API on one machine, signed in as admin.
import base64
import json
import shlex
import time

ADMIN_PASSWORD = "nixos-vm-admin-password"


class Console:
  def __init__(self, machine: QemuMachine) -> None:
    self.machine = machine
    self.jar = "/tmp/admin-cookie.txt"

  def wait(self) -> None:
    self.machine.wait_for_unit("diskyardd.service")
    self.machine.wait_for_unit("diskyard-web.service")
    self.machine.wait_for_open_port(8480)

  def request(self, method: str, path: str, body: Any = None) -> tuple[int, Any]:
    """Returns the HTTP status and the decoded answer."""
    # Only a request with a body gets a pipe: curl leaves the input of any
    # other unread, and the pipe breaks when curl is the first to end.
    pipe = send = ""
    if body is not None:
      pipe = f"echo {base64.b64encode(json.dumps(body).encode()).decode()} | base64 -d | "
      send = "-H 'Content-Type: application/json' --data-binary @-"
    out = self.machine.succeed(
      f"{pipe}curl -sS -b {self.jar} -c {self.jar} -X {method} {send} "
      f"-w '\\n%{{http_code}}' {shlex.quote('http://127.0.0.1:8480' + path)}"
    )
    text, _, code = out.rstrip().rpartition("\n")
    return int(code), json.loads(text) if text.strip() else None

  def call(self, method: str, path: str, body: Any = None) -> Any:
    code, answer = self.request(method, path, body)
    assert 200 <= code < 300, f"{method} {path}: HTTP {code}: {answer}"
    return answer

  def refused(self, method: str, path: str, body: Any, *words: str) -> None:
    code, answer = self.request(method, path, body)
    assert 400 <= code < 500, f"{method} {path} was not refused: HTTP {code}: {answer}"
    for word in words:
      assert word in json.dumps(answer, ensure_ascii=False).replace('\\"', '"'), f"{method} {path}: no {word!r} in {answer}"

  def cli(self, command: str) -> str:
    """Runs the diskyard command beside the web server."""
    return self.machine.succeed(
      "cd / && runuser -u _diskyard -- diskyard --db /var/lib/diskyard/diskyard.db "
      f"--master-key /var/lib/diskyard/master.key {command}"
    )

  def setup(self) -> None:
    code = self.cli("setup-code").strip()
    self.call("POST", "/api/v1/auth/setup", {"setupCode": code, "password": ADMIN_PASSWORD})
    self.login()

  def login(self) -> None:
    self.machine.succeed(f"rm -f {self.jar}")
    self.call("POST", "/api/v1/auth/login", {"name": "admin", "password": ADMIN_PASSWORD})

  def share(self, name: str) -> Any:
    shares = self.call("GET", "/api/v1/shares")["shares"]
    return next(s for s in shares if s["name"] == name)

  def add_job(self, name: str, kind: str, spec: Any, **more: Any) -> str:
    job = {"name": name, "kind": kind, "enabled": True, "spec": spec, **more}
    return str(self.call("POST", "/api/v1/jobs", job)["id"])

  def job(self, job_id: str) -> Any:
    return next(j for j in self.call("GET", "/api/v1/jobs")["jobs"] if j["id"] == job_id)

  def finished(self, job_id: str, run_id: str) -> tuple[Any, str]:
    """Waits for a run and returns it with its log."""
    for _ in range(300):
      runs = self.call("GET", f"/api/v1/jobs/{job_id}/runs")["runs"]
      run = next((r for r in runs if r["id"] == run_id), None)
      if run and run["status"] != "running":
        log = json.dumps(self.request("GET", f"/api/v1/jobs/runs/{run_id}/log")[1])
        return run, log
      time.sleep(1)
    raise Exception(f"run {run_id} of job {job_id} did not end")

  def run_job(self, job_id: str, status: str = "ok") -> Any:
    run, log = self.finished(job_id, self.call("POST", f"/api/v1/jobs/{job_id}/trigger")["id"])
    assert run["status"] == status, f"expected {status}: {run}\n{log}"
    return run

  def pools(self) -> dict[tuple[str, str], Any]:
    return {(p["kind"], p["name"]): p for p in self.call("GET", "/api/v1/storage")["pools"]}

  def wait_storage(self, what: str, good: Callable[[Any], bool], restart: bool = True) -> Any:
    """Waits until the storage report is good; parts of it are read in the background.

    The web server keeps a report for 45 seconds. The command line reads a new
    one: once that is good, one restart makes the web server read it too.
    Without restart, the web server has to get there by itself.
    """
    rep: Any = None
    for _ in range(90):
      rep = self.call("GET", "/api/v1/storage")
      if good(rep):
        return rep
      if restart and good(json.loads(self.cli("storage"))):
        restart = False
        self.machine.succeed("systemctl restart diskyard-web.service")
        self.wait()
      time.sleep(1)
    raise Exception(f"storage never showed {what}: {json.dumps(rep, indent=1)}")

  def in_sync(self, shares: int) -> Any:
    st = self.call("GET", "/api/v1/status")
    assert st["shareCount"] == shares, f"expected {shares} shares: {st}"
    assert st["host"]["inSync"] is True, f"the generated files differ from the database: {st}"
    return st["host"]


def smb(access: str, **more: Any) -> dict[str, Any]:
  return {
    "enabled": True, "browseable": True, "access": access, "recycleBin": False,
    "timeMachine": False, "windowsAcls": False, "audit": False, **more,
  }


NO_SMB: dict[str, Any] = {**smb("private"), "enabled": False}


