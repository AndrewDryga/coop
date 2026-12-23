#!/usr/local/bin/node
'use strict';
// Only the lease crosses the bridge. The command and its environment stay here.
const net = require('node:net');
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
let waiting, child, lostLease = false;
function run(lease) {
  process.env.COOP_GATE_SLOT_HELD = '1';
  child = spawn(args[0], args.slice(1), {stdio:'inherit'});
  for (const sig of ['SIGINT', 'SIGTERM', 'SIGHUP', 'SIGQUIT']) {
    process.on(sig, () => child.kill(sig));
  }
  child.once('error', err => {
    console.error('coop-gate-slot:', err.message);
    process.exit(err.code === 'ENOENT' ? 127 : 126);
  });
  child.once('exit', (code, sig) => {
    if (lease) lease.destroy();
    process.exit(lostLease ? 1 : (code ?? 128 + signals[sig]));
  });
}

function checkDeadline() {
  if (waiting && Date.now() - waiting >= slotWait) {
    console.error('coop-gate-slot: no free slot after 90 minutes. The gate did not start. Check running gates and retry.');
    process.exit(1);
  }
}

function acquire() {
  checkDeadline();
  const lease = net.createConnection('/tmp/coop-gate.sock');
  const lost = () => {
    console.error('coop-gate-slot: lost the host gate slot');
    if (!child) process.exit(1);
    lostLease = true;
    child.kill('SIGTERM');
    setTimeout(() => child.kill('SIGKILL'), 3000).unref();
  };
  lease.on('error', () => lease.destroy());
  lease.once('close', lost);
  lease.setTimeout(15000, () => lease.destroy());
  lease.once('data', reply => {
    lease.setTimeout(0);
    checkDeadline();
    if (reply.toString() === 'G') {
      if (waiting) console.error('Got a gate slot after ' + Math.round((Date.now()-waiting)/1000) + 's');
      run(lease);
      return;
    }
    if (reply.toString() !== 'B') return lease.destroy();
    lease.off('close', lost);
    lease.destroy();
    if (!waiting) {
      waiting = Date.now();
      console.error('Waiting for another gate to finish: 2 already running in this project');
    }
    setTimeout(acquire, 1000);
  });
}

if (process.env.COOP_GATE_SLOT_HELD) run();
else acquire();
