import base64, json, os, sys, urllib.request

BASE = "http://172.25.139.80:18093"
TOKEN = open(os.path.join(os.path.dirname(__file__), "token.txt")).read().strip()
PATH = r"D:\carbonpanel-resume-1126\review\oss303-sweep-1211\Kreatopolis-server-manifest-fixture.zip"
CHUNK = 5 * 1024 * 1024


def call(method, body):
    req = urllib.request.Request(
        f"{BASE}/carbonpanel.v1.UploadService/{method}",
        data=json.dumps(body).encode(),
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + TOKEN},
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=300) as r:
            return json.loads(r.read())
    except urllib.error.HTTPError as e:
        sys.stderr.write(f"{method} {e.code}: {e.read().decode()}\n")
        raise


size = os.path.getsize(PATH)
print("size", size)
init = call("InitUpload", {"filename": "Kreatopolis-server-manifest-fixture.zip", "totalSize": size, "chunkSize": CHUNK})
print("init", {k: v for k, v in init.items() if k != "sessionId"}, "session", init.get("sessionId"))
sid = init["sessionId"]
total = init.get("totalChunks") or (size + CHUNK - 1) // CHUNK
with open(PATH, "rb") as f:
    for i in range(total):
        data = f.read(CHUNK)
        resp = call("UploadChunk", {"sessionId": sid, "chunkIndex": i, "data": base64.b64encode(data).decode()})
        print("chunk", i, len(data), {k: v for k, v in resp.items() if k != "data"}, flush=True)
print("status", call("GetUploadStatus", {"sessionId": sid}))
