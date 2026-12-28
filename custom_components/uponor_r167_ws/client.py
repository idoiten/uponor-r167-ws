"""WebSocket client for uhomed running on the Uponor R-167."""

from __future__ import annotations

import asyncio
from collections.abc import Callable
from datetime import datetime
import json
import logging
from typing import Any

import aiohttp

from homeassistant.util import dt as dt_util

_LOGGER = logging.getLogger(__name__)

RECONNECT_MIN = 2  # seconds
RECONNECT_MAX = 60  # seconds
# uhomed gives up on a change after 120 s and says so; wait a little longer.
COMMAND_TIMEOUT = 150  # seconds
# uhomed reports the radio as lost after a minute without frames. This much
# later the last values are considered out of date (about 5 minutes in all).
RADIO_SILENT_AFTER = 240  # seconds
# The I-167 sends its clock in whole seconds with varying delay; smaller
# differences than this are noise and not worth a new state.
CLOCK_STEP = 2  # seconds


class UponorWsError(Exception):
    """Could not talk to uhomed."""


class UponorWsClient:
    """Keeps a live copy of uhomed's state, pushed over a WebSocket."""

    def __init__(self, session: aiohttp.ClientSession, host: str, port: int) -> None:
        self._session = session
        self.url = f"http://{host}:{port}/ws"
        self.rooms: dict[str, dict[str, Any]] = {}
        self.system: dict[str, Any] = {}
        self.status: dict[str, Any] = {}
        self.device: dict[str, Any] = {}
        # seconds the I-167's clock is ahead of (+) or behind (-) Home Assistant
        self.clock_deviation: int | None = None
        self.connected = False
        # the radio has been quiet so long that the values are out of date
        self.radio_silent = False
        self._silent_timer: asyncio.TimerHandle | None = None
        self._task: asyncio.Task | None = None
        self._first_snapshot = asyncio.Event()
        self._listeners: list[Callable[[str, Any], None]] = []
        self._ws: aiohttp.ClientWebSocketResponse | None = None
        self._next_id = 0
        self._results: dict[int, asyncio.Future] = {}

    def add_listener(self, listener: Callable[[str, Any], None]) -> Callable[[], None]:
        """Register a callback(kind, data); returns a function that removes it."""
        self._listeners.append(listener)
        return lambda: self._listeners.remove(listener)

    def _notify(self, kind: str, data: Any) -> None:
        for listener in list(self._listeners):
            try:
                listener(kind, data)
            except Exception:  # noqa: BLE001
                _LOGGER.exception("Uponor R-167 WS: listener failed")

    @property
    def radio_ok(self) -> bool:
        return self.connected and bool(self.status.get("radio_ok"))

    def _track_radio(self) -> None:
        """Start or stop the countdown to radio_silent from the latest status."""
        if self.status.get("radio_ok"):
            self._cancel_silent_timer()
            self.radio_silent = False
        elif not self.radio_silent and self._silent_timer is None:
            self._silent_timer = asyncio.get_running_loop().call_later(
                RADIO_SILENT_AFTER, self._on_radio_silent
            )

    def _on_radio_silent(self) -> None:
        self._silent_timer = None
        self.radio_silent = True
        _LOGGER.warning("Uponor R-167 WS: no radio traffic, the rooms are unavailable until it returns")
        self._notify("radio_silent", True)

    def _cancel_silent_timer(self) -> None:
        if self._silent_timer:
            self._silent_timer.cancel()
            self._silent_timer = None

    async def start(self, timeout: float = 15) -> None:
        """Start the connection loop and wait for the first snapshot."""
        self._task = asyncio.create_task(self._run())
        try:
            await asyncio.wait_for(self._first_snapshot.wait(), timeout)
        except asyncio.TimeoutError as err:
            await self.stop()
            raise UponorWsError(f"No snapshot from {self.url} within {timeout} s") from err

    async def stop(self) -> None:
        self._cancel_silent_timer()
        if self._task:
            self._task.cancel()
            try:
                await self._task
            except (asyncio.CancelledError, Exception):  # noqa: BLE001
                pass
            self._task = None
        self.connected = False

    async def _run(self) -> None:
        delay = RECONNECT_MIN
        while True:
            try:
                async with self._session.ws_connect(self.url, heartbeat=30, timeout=10) as ws:
                    _LOGGER.info("Uponor R-167 WS: connected to %s", self.url)
                    self._ws = ws
                    delay = RECONNECT_MIN
                    async for msg in ws:
                        if msg.type == aiohttp.WSMsgType.TEXT:
                            try:
                                self._handle(msg.data)
                            except Exception:  # noqa: BLE001
                                # One bad message must not end the connection loop.
                                _LOGGER.exception("Uponor R-167 WS: could not handle %s", msg.data)
                        elif msg.type in (aiohttp.WSMsgType.CLOSED, aiohttp.WSMsgType.ERROR):
                            break
            except asyncio.CancelledError:
                raise
            except (aiohttp.ClientError, asyncio.TimeoutError, OSError) as err:
                _LOGGER.debug("Uponor R-167 WS: connection failed: %s", err)
            except Exception:  # noqa: BLE001
                _LOGGER.exception("Uponor R-167 WS: unexpected error, reconnecting")
            self._ws = None
            for fut in self._results.values():
                if not fut.done():
                    fut.set_exception(UponorWsError("connection lost"))
            self._results.clear()
            if self.connected:
                _LOGGER.warning("Uponor R-167 WS: lost connection to %s, reconnecting", self.url)
                self.connected = False
                self._notify("connection", False)
            await asyncio.sleep(delay)
            delay = min(delay * 2, RECONNECT_MAX)

    def _handle(self, raw: str) -> None:
        try:
            msg = json.loads(raw)
        except ValueError:
            _LOGGER.debug("Uponor R-167 WS: invalid message %s", raw)
            return
        kind, data = msg.get("type"), msg.get("data")
        if kind == "snapshot":
            self.status = data.get("status", {})
            self._track_radio()
            self.system = data.get("system", {})
            self.device = data.get("device") or {}
            new = {r["id"]: r for r in data.get("rooms", [])}
            added = [rid for rid in new if rid not in self.rooms]
            # Merge instead of replace: right after uhomed restarts its
            # snapshot is empty until it has relearned the rooms over the
            # radio, and the entities should keep their last values
            # meanwhile instead of all turning unavailable.
            self.rooms.update(new)
            self.connected = True
            self._first_snapshot.set()
            self._notify("snapshot", added)
        elif kind == "room":
            is_new = data["id"] not in self.rooms
            self.rooms[data["id"]] = data
            self._notify("new_room" if is_new else "room", data["id"])
        elif kind == "system":
            self.system = data
            self._notify("system", data)
        elif kind == "clock":
            self._handle_clock(data)
        elif kind == "device":
            self.device = data or {}
            self._notify("device", data)
        elif kind == "status":
            self.status = data
            self._track_radio()
            self._notify("status", data)
        elif kind == "result":
            fut = self._results.pop(data.get("id"), None)
            if fut and not fut.done():
                if data.get("success"):
                    fut.set_result(None)
                else:
                    fut.set_exception(UponorWsError(data.get("error") or "command failed"))
        elif kind == "error":
            _LOGGER.warning("Uponor R-167 WS: device reported: %s", data)

    def _handle_clock(self, data: dict[str, Any]) -> None:
        """Compare the I-167's clock (sent about every 8 s) with local time."""
        local = dt_util.now().replace(tzinfo=None)
        deviation = round((datetime.fromisoformat(data["time"]) - local).total_seconds())
        if self.clock_deviation is None or abs(deviation - self.clock_deviation) >= CLOCK_STEP:
            self.clock_deviation = deviation
            self._notify("clock", deviation)

    async def set_setpoint(self, room_id: str, value: float, timeout: float = COMMAND_TIMEOUT) -> None:
        """Change a room's setpoint and wait until the controller confirms it."""
        await self._command({"type": "set_setpoint", "room": room_id, "value": value}, timeout)

    async def set_bypass(self, room_id: str, on: bool, timeout: float = COMMAND_TIMEOUT) -> None:
        """Change a room's bypass and wait until it is confirmed."""
        await self._command({"type": "set_bypass", "room": room_id, "value": on}, timeout)

    async def set_comfort_setting(
        self, room_id: str, percent: int, timeout: float = COMMAND_TIMEOUT
    ) -> None:
        """Change a room's comfort setting (0 = off) and wait until it is confirmed."""
        await self._command(
            {"type": "set_comfort_setting", "room": room_id, "value": percent}, timeout
        )

    async def set_eco_mode(self, on: bool, timeout: float = COMMAND_TIMEOUT) -> None:
        """Switch ECO mode (Away on the I-167) and wait until it is confirmed."""
        await self._command({"type": "set_eco_mode", "value": on}, timeout)

    async def set_system_setting(self, key: str, on: bool, timeout: float = COMMAND_TIMEOUT) -> None:
        """Change "autobalance" or "supply_diagnostic" and wait until it is confirmed."""
        await self._command({"type": f"set_{key}", "value": on}, timeout)

    async def set_clock(self, timeout: float = COMMAND_TIMEOUT) -> None:
        """Set the I-167's clock to local time and wait until it is confirmed."""
        value = dt_util.now().strftime("%Y-%m-%dT%H:%M:%S")
        await self._command({"type": "set_clock", "value": value}, timeout)

    async def _command(self, payload: dict[str, Any], timeout: float) -> None:
        if self._ws is None or self._ws.closed:
            raise UponorWsError("not connected to uhomed")
        self._next_id += 1
        cmd_id = self._next_id
        fut = asyncio.get_running_loop().create_future()
        self._results[cmd_id] = fut
        try:
            await self._ws.send_str(json.dumps({**payload, "id": cmd_id}))
            await asyncio.wait_for(fut, timeout)
        except asyncio.TimeoutError as err:
            raise UponorWsError("no answer from uhomed") from err
        except (aiohttp.ClientError, OSError) as err:
            raise UponorWsError(f"connection lost: {err}") from err
        finally:
            self._results.pop(cmd_id, None)


async def async_probe(session: aiohttp.ClientSession, host: str, port: int) -> dict[str, Any]:
    """Connect once and return the first snapshot (used by the config flow)."""
    url = f"http://{host}:{port}/ws"
    try:
        async with session.ws_connect(url, timeout=10) as ws:
            msg = await ws.receive(timeout=10)
            if msg.type != aiohttp.WSMsgType.TEXT:
                raise UponorWsError("unexpected message")
            data = json.loads(msg.data)
            if data.get("type") != "snapshot":
                raise UponorWsError("no snapshot received")
            return data["data"]
    except (aiohttp.ClientError, asyncio.TimeoutError, OSError, ValueError) as err:
        raise UponorWsError(str(err)) from err
