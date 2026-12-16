#!/usr/bin/env python3
"""Keep the Copart member session alive by USING it.

Copart's g2usersessionid is a sliding 8h session: every signed-in request
re-issues it with max-age=28800. Since 2026-12-15 Copart refuses ferret's
scripted login (processLogin -> loginSuccess.html 401, even from a home IP in a
real Chrome window), so the keepalive cannot fall back on logging in. Instead it
calls this hourly: one GET of /loginSuccess.html with the saved cookies, and the
refreshed cookies are written back to the session file.

Exit 0 = refreshed (prints the new expiry), 1 = Copart says not signed in,
2 = no live session in the file / request failed.
"""
import json, os, re, subprocess, sys, tempfile, time

path = sys.argv[1] if len(sys.argv) > 1 else "data/copart-session.json"
proxy = os.environ.get("SALESHISTORY_PROXY", "")
UA = ("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 "
      "(KHTML, like Gecko) Chrome/148.0.0.0 Safari/537.36")

try:
    cookies = json.load(open(path))
except Exception as e:
    print(f"cannot read {path}: {e}"); sys.exit(2)
sess = [c for c in cookies if c.get("name") == "g2usersessionid"]
if not sess or sess[0].get("expires", 0) <= time.time():
    print("g2usersessionid missing or expired: nothing to refresh"); sys.exit(2)

tmpd = tempfile.mkdtemp()
hf, bf = os.path.join(tmpd, "h"), os.path.join(tmpd, "b")
cmd = ["curl", "-s", "-m", "40", "--suppress-connect-headers", "-D", hf, "-o", bf, "-A", UA,
       "-H", "X-Requested-With: XMLHttpRequest",
       "-H", "Cookie: " + "; ".join(f'{c["name"]}={c["value"]}' for c in cookies),
       "https://www.copart.com/loginSuccess.html"]
if proxy:
    cmd[1:1] = ["-x", proxy]
r = subprocess.run(cmd, capture_output=True, text=True)
try:
    head = open(hf).read().replace("\r\n", "\n")
    body = open(bf).read()
except OSError:
    head = body = ""
finally:
    for f in (hf, bf):
        if os.path.exists(f):
            os.remove(f)
    os.rmdir(tmpd)
if r.returncode != 0:
    print(f"request failed (curl exit {r.returncode})"); sys.exit(2)
status = head.split("\n", 1)[0]
if '"result":"success"' not in body:
    print(f"Copart says not signed in ({status})"); sys.exit(1)

now = time.time()
byname = {c["name"]: c for c in cookies}
for line in head.split("\n"):
    if not line.lower().startswith("set-cookie:"):
        continue
    m = re.match(r"\s*([^=;\s]+)=([^;]*)(.*)", line.split(":", 1)[1])
    if not m or m.group(1) not in byname:
        continue
    c = byname[m.group(1)]
    c["value"] = m.group(2)
    ma = re.search(r"max-age=(\d+)", m.group(3), re.I)
    if ma:
        c["expires"] = now + int(ma.group(1))

st = os.stat(path)
fd, tmp = tempfile.mkstemp(dir=os.path.dirname(os.path.abspath(path)))
with os.fdopen(fd, "w") as f:
    json.dump(cookies, f, indent=2)
os.chmod(tmp, st.st_mode & 0o777)
try:
    os.chown(tmp, st.st_uid, st.st_gid)
except PermissionError:
    pass
os.replace(tmp, path)
exp = byname["g2usersessionid"]["expires"]
print("refreshed; g2usersessionid now expires " + time.strftime("%Y-%m-%dT%H:%MZ", time.gmtime(exp)))
