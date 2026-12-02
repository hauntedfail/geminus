#!/usr/bin/env python3
"""geminish command line: the resident poller and a few operator commands.

    python3 cli.py init            create the mailbox session and mark existing mail as history
    python3 cli.py poll            run the poller (what the service unit starts)
    python3 cli.py poll --once     read the mailbox once and exit
    python3 cli.py status          local delivery state, no secrets
    python3 cli.py send --to sibyl "text"
    python3 cli.py inbox
"""
from __future__ import annotations

import argparse
import json
import logging
from logging.handlers import RotatingFileHandler
from pathlib import Path
import signal
import sys
import threading
import time

def _ensure_package(*, load_init: bool = True) -> None:
    """Make sibling modules importable when cli.py is invoked as a script."""
    global __package__
    pkg_dir = Path(__file__).resolve().parent
    pkg_name = pkg_dir.name
    if __package__ in (None, ""):
        parent_dir = str(pkg_dir.parent)
        if parent_dir not in sys.path:
            sys.path.insert(0, parent_dir)
        __package__ = pkg_name
    existing = sys.modules.get(pkg_name)
    if load_init:
        if existing is None or not hasattr(existing, "__file__"):
            sys.modules.pop(pkg_name, None)
            import importlib
            importlib.import_module(pkg_name)
    elif existing is None:
        import types
        pkg = types.ModuleType(pkg_name)
        pkg.__path__ = [str(pkg_dir)]
        pkg.__package__ = pkg_name
        sys.modules[pkg_name] = pkg


log = logging.getLogger("geminish")
RING_FLOOR = 1.0  # seconds between two reads caused by rings, however many rings arrive
OTA_DRAIN_TIMEOUT_SECONDS = 300.0
OTA_RESTART_RETRY_SECONDS = 30.0


def _open():
    _ensure_package(load_init=True)
    from .config import load, prepare_state_dir
    from .mailbox import Mailbox
    from .store import Store
    cfg = load()
    prepare_state_dir(cfg)
    mailbox = Mailbox(cfg.base_url, cfg.api_key, cfg.workspace, cfg.session,
                      timeout=cfg.http_timeout, e2ee_url=cfg.e2ee_url, e2ee_secret=cfg.secret)
    return cfg, Store(cfg.store_path), mailbox


def _logging(cfg, to_file: bool) -> None:
    handlers: list[logging.Handler] = [logging.StreamHandler()]
    if to_file:
        handlers = [RotatingFileHandler(cfg.state_dir / "poller.log", maxBytes=1_000_000, backupCount=3,
                                        encoding="utf-8")]
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s", handlers=handlers)


def cmd_init(_args) -> int:
    from . import client
    cfg, store, mailbox = _open()
    mailbox.ensure_session(tuple(member.peer for member in cfg.membership.members))
    client.sync(cfg, store, mailbox)
    print(json.dumps({"ok": True, "me": cfg.me, "session": cfg.session, **store.summary()}))
    return 0


def _wait(delay: float, stop: threading.Event, ring: threading.Event) -> bool:
    """Wait up to ``delay`` seconds for the next read. True means a doorbell ended the wait early.

    The ring is cleared here, before the read it causes, so a ring that arrives during that read
    is still set afterwards and causes one more."""
    deadline = time.monotonic() + delay
    while not stop.is_set():
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            return False
        if ring.wait(min(1.0, remaining)):
            ring.clear()
            return True
    return False


def _ring_gap(last_read: float, now: float) -> float:
    """How long a read caused by a ring still has to wait, so a flood of rings cannot flood Honcho."""
    return max(0.0, RING_FLOOR - (now - last_read))


def _push_status(cfg, store, now: float | None = None) -> dict:
    """What `status` shows about the doorbell. Never the endpoint itself: it is a capability."""
    state = store.get_meta("push_state")
    idle = (time.time() if now is None else now) - store.last_sync()
    if state and idle > max(60.0, 3 * cfg.poll_seconds):
        state += f" (no mailbox read for {idle:.0f}s: the poller is stopped, or busy with a turn it started)"
    return {"enabled": cfg.push, "registered": cfg.push and bool(store.get_meta("push_endpoint")), "state": state}


def _prepare_push(cfg, store, stop: threading.Event, ring: threading.Event, *, once: bool) -> None:
    """A resident poller owns the push state; a one-shot read must not touch a running poller's."""
    if once:
        return
    store.set_meta("push_state", None)  # whatever an earlier poller left behind is no longer true
    if cfg.push:
        _start_listener(cfg, stop, ring)


def _start_listener(cfg, stop: threading.Event, ring: threading.Event) -> None:
    """The doorbell runs beside the timer and only ever makes the next read happen sooner."""
    _ensure_package(load_init=True)
    from . import push
    from .mailbox import Mailbox
    from .store import Store
    listener = push.Listener(
        me=cfg.me, secret=cfg.secret, store=Store(cfg.store_path), on_ring=ring.set,
        directory=Mailbox(cfg.base_url, cfg.api_key, cfg.workspace, cfg.session,
                          timeout=cfg.http_timeout, e2ee_url=cfg.e2ee_url, e2ee_secret=cfg.secret))
    threading.Thread(target=listener.run, args=(stop,), name="geminish-push", daemon=True).start()


def _in_flight_counts(owner, active_delegates_fn=None) -> tuple[int, int]:
    """Return ``(active_bridge_workers, active_delegated_threads)``."""
    workers = owner.active_workers() if hasattr(owner, "active_workers") else 0
    if active_delegates_fn is None:
        _ensure_package(load_init=True)
        from . import client
        delegates_fn = client.active_delegates
    else:
        delegates_fn = active_delegates_fn
    delegates = delegates_fn()
    return workers, delegates


def _try_restart_poller(restart_fn=None) -> bool:
    """Invoke ``ota.restart_poller()`` safely; return False on error instead of crashing cmd_poll."""
    if restart_fn is None:
        _ensure_package(load_init=True)
        from . import ota
        fn = ota.restart_poller
    else:
        fn = restart_fn
    try:
        fn()
        return True
    except Exception as exc:
        log.warning("ota: poller restart failed (will retry later): %s", exc)
        return False


def _maybe_restart_after_drain(owner, *, restart_fn=None, active_delegates_fn=None) -> bool:
    """Restart the poller once all in-flight bridge workers and delegated tasks reach zero."""
    workers, delegates = _in_flight_counts(owner, active_delegates_fn=active_delegates_fn)
    if workers == 0 and delegates == 0:
        log.info("ota: all active workers and delegated tasks drained; restarting poller")
        return _try_restart_poller(restart_fn=restart_fn)
    return False


def cmd_poll(args) -> int:
    _ensure_package(load_init=True)
    from . import __version__, bridge, client, ota
    from .mailbox import MailboxError
    cfg, store, mailbox = _open()
    _logging(cfg, to_file=not args.once and not args.foreground)
    stop, ring = threading.Event(), threading.Event()

    def _stop(*_):
        stop.set()
    signal.signal(signal.SIGTERM, _stop)
    signal.signal(signal.SIGINT, _stop)
    log.info("geminish %s polling as %s every %.0fs (wake=%s, max_hops=%d, push=%s)", __version__, cfg.me,
             cfg.poll_seconds, cfg.wake, cfg.max_hops, cfg.push)
    _prepare_push(cfg, store, stop, ring, once=args.once)
    owner = bridge.Bridge(cfg, store, bridge.Api(mailbox))
    ota_cfg = ota.ota_settings(cfg)
    ota_interval = float(ota_cfg.get("interval_seconds", ota.DEFAULT_INTERVAL_SECONDS))
    next_ota = time.monotonic() + 15.0 if ota_cfg.get("enabled") and not args.once else float("inf")
    pending_restart = False
    drain_active = False
    drain_deadline = 0.0
    next_restart_attempt = 0.0
    failures = 0
    while True:
        now_mono = time.monotonic()
        if drain_active:
            workers, delegates = _in_flight_counts(owner)
            if workers == 0 and delegates == 0:
                if _try_restart_poller():
                    return 0
                drain_active = False
                owner.cancel_drain()
                next_restart_attempt = time.monotonic() + OTA_RESTART_RETRY_SECONDS
            elif now_mono >= drain_deadline:
                log.warning(
                    "ota: drain timed out after %.0fs with %d worker(s) and %d delegate(s) still active; "
                    "resuming intake and keeping restart scheduled",
                    OTA_DRAIN_TIMEOUT_SECONDS, workers, delegates,
                )
                drain_active = False
                owner.cancel_drain()
                next_restart_attempt = time.monotonic() + OTA_RESTART_RETRY_SECONDS
            else:
                stop.wait(1.0)
                if stop.is_set():
                    log.info("stopping")
                    return 0
                continue
        elif pending_restart and now_mono >= next_restart_attempt:
            workers, delegates = _in_flight_counts(owner)
            if workers == 0 and delegates == 0:
                if _try_restart_poller():
                    return 0
                next_restart_attempt = time.monotonic() + OTA_RESTART_RETRY_SECONDS
            else:
                drain_active = True
                drain_deadline = time.monotonic() + OTA_DRAIN_TIMEOUT_SECONDS
                owner.begin_drain()
                log.info(
                    "ota: retrying bounded drain before restart (%d worker(s), %d delegate(s) active)",
                    workers, delegates,
                )
                continue
        last_read = time.monotonic()
        try:
            released = store.recover(cfg.wake_timeout, active_ids=client.active_delegate_ids())
            if released:
                log.warning("%d unfinished wake(s) moved to the inbox", released)
            wakes = client.sync(cfg, store, mailbox)
            # The owner's prompts start before any mail turn: a mail turn holds this loop until
            # it ends, a geminus conversation and delegated tasks run in workers of their own.
            started = owner.poll()
            if started:
                log.info("geminus: %d conversation(s) picked up", started)
            for result in client.deliver(cfg, store, wakes, mailbox=mailbox, background=not args.once):
                log.info("wake %s from %s: %s", result["id"], result["from"], result["detail"])
            if failures:
                log.info("mailbox reachable again after %d failed reads", failures)
            failures = 0
        except MailboxError as exc:
            failures += 1
            if failures in (1, 10) or failures % 100 == 0:
                log.warning("mailbox read failed (%d in a row): %s", failures, exc)
        except Exception:
            failures += 1
            log.exception("poll cycle failed")
        if time.monotonic() >= next_ota:
            next_ota = time.monotonic() + ota_interval
            if not pending_restart:
                try:
                    res = ota.update_geminish(cfg, __version__)
                    if res.get("updated"):
                        pending_restart = True
                        workers, delegates = _in_flight_counts(owner)
                        if workers == 0 and delegates == 0:
                            if _try_restart_poller():
                                return 0
                            next_restart_attempt = time.monotonic() + OTA_RESTART_RETRY_SECONDS
                        else:
                            drain_active = True
                            drain_deadline = time.monotonic() + OTA_DRAIN_TIMEOUT_SECONDS
                            owner.begin_drain()
                            log.info(
                                "ota: geminish updated; deferring restart until %d worker(s) and %d delegate(s) drain",
                                workers, delegates,
                            )
                            continue
                except Exception as exc:
                    log.warning("ota: geminish check failed: %s", exc)
            try:
                ota.update_geminus_cli(cfg)
            except Exception as exc:
                log.warning("ota: geminus check failed: %s", exc)
        if args.once:
            wait_budget = cfg.wake_timeout + sum(owner._session_lock_retry_delays)
            owner.wait(wait_budget)
            client.wait_delegates(wait_budget)
            return 0 if failures == 0 else 1
        # Back off while Honcho is unreachable, up to five minutes; mail waits there meanwhile.
        delay = min(300.0, cfg.poll_seconds * (2 ** min(failures, 5))) if failures else cfg.poll_seconds
        if _wait(delay, stop, ring):
            stop.wait(_ring_gap(last_read, time.monotonic()))
            log.info("push: ring, reading the mailbox now")
        if stop.is_set():
            log.info("stopping")
            return 0


def cmd_status(_args) -> int:
    _ensure_package(load_init=True)
    from . import __version__, bridge
    cfg, store, _ = _open()
    print(json.dumps({"version": __version__, "me": cfg.me, "session": cfg.session,
                      "members": list(cfg.membership.authorized), "honcho": cfg.base_url,
                      "wake": cfg.wake, "max_hops": cfg.max_hops, "hermes_bin": cfg.hermes_bin or None,
                      "state": str(cfg.store_path),
                      "push": _push_status(cfg, store),
                      "geminus": {"enabled": (cfg.geminus or {}).get("enabled", True) is not False,
                                  "harnesses": [h.id for h, _ in bridge.available(cfg)]},
                      **store.summary()}, indent=2))
    return 0


def cmd_send(args) -> int:
    _ensure_package(load_init=True)
    from . import client
    cfg, store, mailbox = _open()
    text = args.text if args.text is not None else sys.stdin.read()
    result = client.send(cfg, store, mailbox, text, to=args.to, kind=args.kind, stage=args.stage,
                         expects_reply=args.expects_reply, notify=args.notify, ref=args.ref)
    print(json.dumps(result, ensure_ascii=False, indent=2))
    return 0 if result.get("ok") else 1


def cmd_inbox(args) -> int:
    _ensure_package(load_init=True)
    from . import client
    cfg, store, mailbox = _open()
    client.sync(cfg, store, mailbox, inline=True)
    print(client.render_inbox(store.take_inbox(ref=args.ref)) or "(no new geminise mail)")
    return 0


def cmd_update(_args) -> int:
    _ensure_package(load_init=True)
    from . import __version__, ota
    cfg, _, _ = _open()
    plugin_res = ota.update_geminish(cfg, __version__)
    try:
        cli_res = ota.update_geminus_cli(cfg)
    except ota.OTAError as exc:
        cli_res = {"ok": False, "error": str(exc)}
    print(json.dumps({"geminish": plugin_res, "geminus": cli_res}, ensure_ascii=False, indent=2))
    return 0


def cmd_release(args) -> int:
    _ensure_package(load_init=True)
    from . import ota
    cfg, _, _ = _open()
    manifest = ota.trigger_plugin_release(cfg, args.version)
    print(json.dumps({"ok": True, "version": manifest["version"], "files": manifest["files"]},
                     ensure_ascii=False, indent=2))
    return 0


def cmd_delegate(args) -> int:
    _ensure_package(load_init=True)
    from . import handle_delegate
    task = args.task if args.task is not None else sys.stdin.read()
    raw = handle_delegate({"to": args.to, "task": task, "wait_seconds": args.wait, "ref": args.ref})
    print(raw)
    try:
        return 0 if json.loads(raw).get("ok") else 1
    except ValueError:
        return 1


def cmd_p2p_exec(args) -> int:
    _ensure_package(load_init=False)
    from . import p2p_bridge
    return p2p_bridge.serve_stdio(
        args.local_peer_pub,
        args.owner_pubs,
        default_cwd=args.cwd,
        replay_state_path=args.replay_state,
        timeout=args.timeout,
    )


def main(argv: list[str] | None = None) -> int:
    args_list = sys.argv[1:] if argv is None else list(argv)
    if args_list and args_list[0] == "p2p-exec":
        _ensure_package(load_init=False)
        from . import p2p_bridge
        return p2p_bridge.main(args_list[1:])

    _ensure_package(load_init=True)
    from . import client, ota
    from .config import ConfigError
    from .mailbox import MailboxError

    parser = argparse.ArgumentParser(prog="geminish", description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("init").set_defaults(func=cmd_init)
    poll = sub.add_parser("poll")
    poll.add_argument("--once", action="store_true")
    poll.add_argument("--foreground", action="store_true", help="log to stderr instead of poller.log")
    poll.set_defaults(func=cmd_poll)
    sub.add_parser("status").set_defaults(func=cmd_status)
    send = sub.add_parser("send")
    send.add_argument("text", nargs="?")
    send.add_argument("--to", required=True)
    send.add_argument("--kind", default="free_talk")
    send.add_argument("--stage", default="done", choices=client.STAGES)
    send.add_argument("--expects-reply", default="none", choices=client.EXPECTS)
    send.add_argument("--notify", default="mention", choices=client.NOTIFY)
    send.add_argument("--ref", default=None)
    send.set_defaults(func=cmd_send)
    inbox = sub.add_parser("inbox")
    inbox.add_argument("--ref", default=None)
    inbox.set_defaults(func=cmd_inbox)
    sub.add_parser("update").set_defaults(func=cmd_update)
    rel = sub.add_parser("release")
    rel.add_argument("version")
    rel.set_defaults(func=cmd_release)
    deleg = sub.add_parser("delegate")
    deleg.add_argument("task", nargs="?")
    deleg.add_argument("--to", required=True)
    deleg.add_argument("--wait", type=int, default=240)
    deleg.add_argument("--ref", default=None)
    deleg.set_defaults(func=cmd_delegate)
    p2p_exec = sub.add_parser("p2p-exec")
    p2p_exec.add_argument("--local-peer-pub", required=True)
    p2p_exec.add_argument("--owner-pub", action="append", required=True, dest="owner_pubs")
    p2p_exec.add_argument("--cwd", default=None)
    p2p_exec.add_argument("--replay-state", default=None)
    p2p_exec.add_argument("--timeout", type=float, default=3600.0)
    p2p_exec.set_defaults(func=cmd_p2p_exec)
    args = parser.parse_args(args_list)
    try:
        return args.func(args)
    except (ConfigError, client.SendError, MailboxError, ota.OTAError) as exc:
        print(f"geminish: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
