import json, socket, struct, sys, time

HOST = "172.25.139.80"
PORT = 25565
PROTO = 767  # Minecraft 1.21.1


def varint(n):
    out = b""
    while True:
        b = n & 0x7F
        n >>= 7
        if n:
            out += bytes([b | 0x80])
        else:
            out += bytes([b])
            return out


def read_varint(s):
    n = shift = 0
    while True:
        b = s.recv(1)
        if not b:
            raise EOFError("eof")
        b = b[0]
        n |= (b & 0x7F) << shift
        if not b & 0x80:
            return n
        shift += 7


def pack_string(s):
    b = s.encode()
    return varint(len(b)) + b


def packet(payload):
    return varint(len(payload)) + payload


def main():
    t0 = time.time()
    s = socket.create_connection((HOST, PORT), timeout=10)
    hs = varint(0) + varint(PROTO) + pack_string(HOST) + struct.pack(">H", PORT) + varint(1)
    s.sendall(packet(hs) + packet(varint(0)))
    length = read_varint(s)
    data = b""
    while len(data) < length:
        data += s.recv(length - len(data))
    # packet id
    i = 0
    pid, i = data[0], 1
    slen, i = data[i], i + 1  # single-byte varint length is enough here
    if slen & 0x80:
        slen = (slen & 0x7F) | (data[i] << 7)
        i += 1
    payload = json.loads(data[i:i + slen].decode())
    print(json.dumps({"connect_ms": round((time.time() - t0) * 1000), "status": payload}, indent=2))
    # login start handshake only (state 2), protocol 767, offline name; expect a login response/disconnect packet
    hs2 = varint(0) + varint(PROTO) + pack_string(HOST) + struct.pack(">H", PORT) + varint(2)
    login = varint(0) + pack_string("OSS303Probe")
    s.sendall(packet(hs2) + packet(login))
    s.settimeout(15)
    try:
        n = read_varint(s)
        resp = b""
        while len(resp) < n:
            resp += s.recv(n - len(resp))
        print("login_state2_response_bytes", len(resp), "first", resp[:40].hex())
        # decode disconnect reason if present: packet id 0 then string
        if resp and resp[0] == 0:
            print("login_response_packet_id", resp[0])
    except Exception as e:
        print("login_probe_exception", type(e).__name__, str(e))
    s.close()


if __name__ == "__main__":
    main()
