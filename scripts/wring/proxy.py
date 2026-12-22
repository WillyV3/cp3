# proxy.py <listen> <target> <freeze-file>: a TCP relay that holds every byte,
# both ways, while <freeze-file> exists. A link that is down, then comes back.
import asyncio, os, sys
L, T, F = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3]
async def pump(r, w):
    try:
        while True:
            d = await r.read(65536)
            if not d: break
            while os.path.exists(F): await asyncio.sleep(0.05)
            w.write(d); await w.drain()
    except Exception: pass
    finally:
        try: w.close()
        except Exception: pass
async def handle(r, w):
    try: r2, w2 = await asyncio.open_connection("127.0.0.1", T)
    except Exception:
        w.close(); return
    await asyncio.gather(pump(r, w2), pump(r2, w))
async def main():
    s = await asyncio.start_server(handle, "127.0.0.1", L)
    async with s: await s.serve_forever()
asyncio.run(main())
