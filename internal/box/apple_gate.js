#!/usr/local/bin/node
'use strict';
// Only the lease crosses the bridge. The command and its environment stay here.
const net = require('node:net');
const fs = require('node:fs');
const {spawn} = require('node:child_process');
const {signals} = require('node:os').constants;
const args = process.argv.slice(2);
if (args[0] === '--') args.shift();
if (!args.length) {
  console.error('usage: coop-gate-slot [--] <command> [<args>...]');
  process.exit(2);
}

// Only the wait for a host lease is bounded. Never interrupt a running check.
const slotWait = 90 * 60 * 1000;
// Only a lease owner starts a process group. Nested checks stay in it.
const docker = typeof dockerGate !== 'undefined' && !process.env.COOP_GATE_SLOT_HELD;
let waiting, child, lostLease = false, stopping = false;
// A Docker child is the flock wrapper. Its command can outlive the shell,
// so cancellation targets the entire group and waits for the last member.
function signalGroup(signal) {
  if (!docker) return child.kill(signal);
  try { process.kill(-child.pid, signal); return true; }
  catch (err) { if (err.code !== 'ESRCH') throw err; return false; }
}

function stop(signal) {
  signalGroup(signal);
  if (stopping) return;
  stopping = true;
  if (docker || lostLease) setTimeout(() => signalGroup('SIGKILL'), 3000).unref();
}

function run(lease, useDisk = false) {
  let diskScratch = false;
  // Docker still takes the shared flock for compatibility with existing boxes.
  if (docker) {
    process.env.COOP_HOST_GATE_DEADLINE = String(Math.ceil((started + slotWait) / 1000));
    args.unshift('/bin/sh', '-c', dockerGate, process.argv[1]);
  } else {
    process.env.COOP_GATE_SLOT_HELD = '1';
  }
  // Apple has no gate tmpfs. Docker uses disk when the VM's memory
  // allowance is busy. Nested gates inherit the outer gate's folder.
  if ((useDisk || typeof dockerGate === 'undefined') && process.env.COOP_BOX === '1' && !process.env.TMPDIR) {
    try {
      const scratch = fs.mkdtempSync('/tmp/coop-gate-run.');
      diskScratch = true;
      process.env.TMPDIR = scratch;
      process.env.GOTMPDIR ||= scratch;
      process.once('exit', () => {
        try { fs.rmSync(scratch, {recursive: true, force: true}); }
        catch (err) { console.error('coop-gate-slot:', err.message); }
      });
    } catch (err) {
      console.error('coop-gate-slot: cannot create private scratch:', err.message);
      // A disk grant cannot fall back to the unreserved memory mount.
      if (useDisk) process.env.TMPDIR = '/tmp';
    }
  }
  child = spawn(args[0], args.slice(1), {stdio:'inherit', detached:docker});
  for (const sig of ['SIGINT', 'SIGTERM', 'SIGHUP', 'SIGQUIT']) {
    process.on(sig, () => stop(sig));
  }
  child.once('error', err => {
    console.error('coop-gate-slot:', err.message);
    process.exit(err.code === 'ENOENT' ? 127 : 126);
  });
  child.once('exit', function finished(code, sig) {
    if (docker && stopping && signalGroup(0)) return setTimeout(finished, 40, code, sig);
    if (lease) lease.destroy();
    if (diskScratch && code && !lostLease) {
      try {
        const {bavail, bsize} = fs.statfsSync('/tmp');
        const free = Math.floor(bavail * bsize / 1048576);
        if (free < 4096) console.error(`coop-gate-slot: ${free} MiB free in /tmp. If the build ran out of space, free space or set TMPDIR to a larger folder.`);
      } catch { /* A diagnostic must never change the exit status. */ }
    }
    process.exit(lostLease ? 1 : (code ?? 128 + signals[sig]));
  });
}

function checkDeadline() {
  if (Date.now() - started >= slotWait) {
    console.error('coop-gate-slot: no free slot after 90 minutes. The gate did not start. Check running gates and retry.');
    process.exit(1);
  }
}

function acquire() {
  checkDeadline();
  const lease = net.createConnection(docker ? '/coop/tasks/gate.sock' : '/tmp/coop-gate.sock');
  const lost = () => {
    if (!child) {
      checkDeadline();
      console.error('coop-gate-slot: lost the connection while waiting for a gate slot. The gate did not start.');
      process.exit(1);
    }
    console.error('coop-gate-slot: lost the host gate slot');
    lostLease = true;
    stop('SIGTERM');
  };
  lease.on('error', () => lease.destroy());
  lease.once('close', lost);
  lease.setTimeout(15000);
  lease.on('timeout', () => { checkDeadline(); lease.destroy(); });
  lease.on('data', function receive(reply) {
    // The host can grant a queued request before the first byte is read.
    for (const status of reply.toString()) {
      checkDeadline();
      if (status === 'G' || (docker && status === 'D')) {
        lease.off('data', receive);
        lease.setTimeout(0);
        if (waiting) console.error('Got a gate slot after ' + Math.round((Date.now()-waiting)/1000) + 's');
        run(lease, status === 'D');
        return;
      }
      if (status !== 'B' && status !== 'W') return lease.destroy();
      if (!waiting) {
        waiting = Date.now();
        console.error('Waiting for another gate to finish in this project');
      }
      if (status === 'W') {
        // Stay connected so the host retains our place and observes EOF.
        lease.setTimeout(Math.max(1, slotWait - (Date.now()-started)));
        continue;
      }
      lease.off('close', lost);
      lease.destroy();
      setTimeout(acquire, 1000);
      return;
    }
  });
}

const started = Date.now();
if (process.env.COOP_GATE_SLOT_HELD) run();
else acquire();
