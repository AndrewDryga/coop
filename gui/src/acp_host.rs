//! One desktop recovery helper for all projects. Project workers keep their
//! own ACP pipes, process identity, credentials and service lifetimes.

use std::io::{self, Read, Write};
use std::os::fd::{AsRawFd, OwnedFd};
use std::os::unix::net::UnixStream;
use std::os::unix::process::CommandExt;
use std::process::{Child, Command, Stdio};
use std::sync::Mutex;
use std::time::{Duration, Instant};

use crate::live;

struct Host {
    process: Child,
    stream: UnixStream,
    last_scan: Option<Instant>,
}

impl Host {
    fn start() -> io::Result<Self> {
        let (stream, peer) = UnixStream::pair()?;
        stream.set_read_timeout(Some(Duration::from_secs(10)))?;
        stream.set_write_timeout(Some(Duration::from_secs(1)))?;
        let process = Command::new(live::find("coop"))
            .arg("__desktop-acp-host")
            .env("PATH", live::child_path())
            .stdin(Stdio::from(OwnedFd::from(peer.try_clone()?)))
            .stdout(Stdio::from(OwnedFd::from(peer)))
            .stderr(Stdio::null())
            .spawn()?;
        Ok(Self { process, stream, last_scan: None })
    }

    fn recover(&mut self, requested: Instant) -> io::Result<u8> {
        // Only requests queued before the scan began can share it. A project
        // could have crashed after the scan had already checked that project.
        if self.last_scan.is_some_and(|start| start >= requested) {
            return Ok(b'+');
        }
        let start = Instant::now();
        self.stream.write_all(b"D")?;
        let mut reply = [0];
        self.stream.read_exact(&mut reply)?;
        self.last_scan = (reply == *b"+").then_some(start);
        Ok(reply[0])
    }
}

fn recover() -> u8 {
    static HOST: Mutex<Option<Host>> = Mutex::new(None);
    let requested = Instant::now();
    let mut host = HOST.lock().unwrap_or_else(|e| e.into_inner());
    if requested.elapsed() >= Duration::from_secs(10) {
        return b'-';
    }
    if host.is_none() {
        *host = Host::start().ok();
    }
    let Some(service) = host.as_mut() else { return b'-' };
    match service.recover(requested) {
        Ok(reply) => reply,
        Err(_) => {
            // Close a broken stream before another request can read a late reply.
            let _ = service.process.kill();
            let _ = service.process.wait();
            *host = None;
            b'-'
        }
    }
}

/// After an unclean exit use the same bounded recovery pass as a new Docker
/// project session. The host checks each run's ownership before cleanup.
pub fn after_interruption(shared: std::sync::Arc<crate::model::Shared>) {
    std::thread::spawn(move || {
        let start = Instant::now();
        let result = match recover() {
            b'+' => "Finished",
            b'~' => "Incomplete · runs again at the next agent start",
            _ => "Helper unavailable · runs again at the next agent start",
        };
        crate::diagnostics::note("", "Docker recovery", start.elapsed().as_secs_f64(), result);
        shared.poke.store(true, std::sync::atomic::Ordering::Relaxed);
    });
}

/// Give just this worker one private request. A project that never asks
/// for Docker recovery never starts the shared helper.
pub fn attach(command: &mut Command) -> io::Result<UnixStream> {
    let (mut ours, theirs) = UnixStream::pair()?;
    let fd = theirs.as_raw_fd();
    if fd < 3 {
        return Err(io::Error::other("No private descriptor available"));
    }
    ours.set_read_timeout(Some(Duration::from_secs(30)))?;
    std::thread::Builder::new().spawn(move || {
        let mut request = [0];
        if ours.read_exact(&mut request).is_ok() && request == *b"D" {
            let _ = ours.write_all(&[recover()]);
        }
    })?;
    command.env("COOP_DESKTOP_ACP_RECOVERY_FD", fd.to_string());
    // SAFETY: only async-signal-safe fcntl runs after fork. The parent keeps
    // its descriptor close-on-exec, including for concurrent project starts.
    unsafe {
        command.pre_exec(move || {
            if libc::fcntl(fd, libc::F_SETFD, 0) < 0 {
                return Err(io::Error::last_os_error());
            }
            Ok(())
        });
    }
    Ok(theirs)
}
