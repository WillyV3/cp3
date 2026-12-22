# sink.py <socket> <out>: stands in for Claude's inbound message socket; appends what a session would be shown.
import socketserver, sys, json, time
class H(socketserver.StreamRequestHandler):
    def handle(self):
        for line in self.rfile:
            try: d = json.loads(line)
            except Exception: continue
            if d.get("type") == "user":
                open(sys.argv[2], "a").write(time.strftime("%H:%M:%S ") + d["message"]["content"].replace("\n", " ")[:300] + "\n")
socketserver.ThreadingUnixStreamServer(sys.argv[1], H).serve_forever()
