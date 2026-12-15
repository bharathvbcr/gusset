//! Persistent Unix-domain socket IPC server running the exact same
//! `transportbench::spin_work` loop as the in-process transports.

#[cfg(unix)]
fn main() {
    use std::io::{Read, Write};
    use std::os::unix::net::{UnixListener, UnixStream};
    use std::thread;

    let path = std::env::args()
        .nth(1)
        .expect("usage: transport-ipc-server <socket-path>");
    let _ = std::fs::remove_file(&path);
    let listener = UnixListener::bind(&path).expect("bind unix socket");

    for incoming in listener.incoming() {
        let stream = match incoming {
            Ok(s) => s,
            Err(_) => continue,
        };
        thread::spawn(move || handle_conn(stream));
    }

    fn handle_conn(mut stream: UnixStream) {
        let mut req = [0u8; 8];
        while stream.read_exact(&mut req).is_ok() {
            let iters = u64::from_le_bytes(req);
            let res = transportbench::spin_work(iters);
            if stream.write_all(&res.to_le_bytes()).is_err() {
                break;
            }
        }
    }
}

#[cfg(not(unix))]
fn main() {
    panic!("transport-ipc-server requires Unix domain sockets");
}
