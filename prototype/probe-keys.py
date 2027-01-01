import pty,os,sys,time,select,struct,fcntl,termios,signal
via,leave,keys=sys.argv[1],sys.argv[2],[(float(k.split(":")[0]),{"C":b"\x03","d":b"d"}[k.split(":")[1]]) for k in sys.argv[3:]]
pid,fd=pty.fork()
if pid==0:
    a=["four","table",leave,"20"]
    os.execvp(*(("gh",["gh","see",*a]) if via=="gh" else ("node",["node","see.js",*a])))
fcntl.ioctl(fd,termios.TIOCSWINSZ,struct.pack("HHHH",40,100,0,0))
t=time.time(); out=b""; pressed=None; rc=None; answered=False
while time.time()-t<8:
    if keys and time.time()-t>keys[0][0]: os.write(fd,keys.pop(0)[1]); pressed=pressed or time.time()
    if select.select([fd],[],[],0.05)[0]:
        try: out+=os.read(fd,65536)
        except OSError: pass
        if b'\x1b[6n' in out and not answered: os.write(fd,b'\x1b]11;rgb:0000/0000/0000\x1b\\\x1b[1;1R'); answered=True
    p,st=os.waitpid(pid,os.WNOHANG)
    if p: rc=os.waitstatus_to_exitcode(st); break
took=time.time()-pressed if pressed else -1
if rc is None: os.killpg(pid,signal.SIGKILL); os.waitpid(pid,0)
last=[l for l in out.decode(errors="replace").split("\x1b[J")[-1].splitlines() if l.strip()][-2:]
print(f"{via} {leave} {sys.argv[3:]} | exit {rc} | {took:.1f}s after first key | {last}")
