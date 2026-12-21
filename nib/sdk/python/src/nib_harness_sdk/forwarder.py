"""Async ordered thin forwarder with automatic Flush barrier support."""

from __future__ import annotations

import asyncio
import contextlib
import inspect
import logging
import time
import uuid
from collections import defaultdict, deque
from collections.abc import Awaitable, Callable
from contextvars import ContextVar
from dataclasses import dataclass
from typing import Any

from nib.harness.v2 import harness_pb2

from nib_harness_sdk.scrub import scrub_session_event

logger = logging.getLogger(__name__)

_ACTIVE_CALLBACK_FORWARDERS: ContextVar[frozenset[int]] = ContextVar(
    "nib_active_callback_forwarders", default=frozenset()
)
_SESSION_EVENT_FIELDS = frozenset(harness_pb2.SessionEvent.DESCRIPTOR.fields_by_name)
_TURN_RESULT_FIELDS = frozenset(harness_pb2.TurnResult.DESCRIPTOR.fields_by_name)


def _filter_kwargs(fields: frozenset[str], kwargs: dict[str, Any]) -> dict[str, Any]:
    return {key: value for key, value in kwargs.items() if key in fields}


def make_session_event(**kwargs: Any) -> harness_pb2.SessionEvent:
    """Build a v2 SessionEvent with safe defaults and field filtering."""
    payload = _filter_kwargs(_SESSION_EVENT_FIELDS, kwargs)
    payload.setdefault("event_id", uuid.uuid4().hex)
    if "timestamp_unix_nano" not in payload:
        payload["timestamp_unix_nano"] = time.time_ns()
    if "kind" in payload and isinstance(payload["kind"], str):
        payload["kind"] = getattr(
            harness_pb2,
            payload["kind"].upper(),
            harness_pb2.SESSION_EVENT_KIND_UNSPECIFIED,
        )
    return harness_pb2.SessionEvent(**payload)


@dataclass(slots=True)
class _Barrier:
    future: asyncio.Future[None]


@dataclass(slots=True, eq=False)
class _HostSlot:
    future: asyncio.Future[Any]


class AsyncPipeQueue:
    """Single-source FIFO async queue with a causal flush barrier sentinel."""

    def __init__(
        self,
        send: Callable[[Any], Awaitable[None] | None],
        *,
        name: str = "",
        maxsize: int = 0,
    ) -> None:
        if not callable(send):
            raise TypeError("AsyncPipeQueue requires a callable send")
        self._send = send
        self.name = name
        self._maxsize = int(maxsize)
        if self._maxsize < 0:
            raise ValueError("maxsize must be >= 0")
        self._items: deque[Any] = deque()
        self._available = asyncio.Event()
        self._space = asyncio.Event()
        self._worker: asyncio.Task[None] | None = None
        self._closed = False
        self._error: BaseException | None = None

    def start(self) -> asyncio.Task[None]:
        if self._closed:
            raise RuntimeError("AsyncPipeQueue is closed")
        if self._error is not None:
            raise self._error
        if self._worker is None or self._worker.done():
            self._worker = asyncio.get_running_loop().create_task(
                self._run(), name=f"nib-pipe-queue-{self.name or id(self)}"
            )
        return self._worker

    async def _run(self) -> None:
        while True:
            while not self._items and not self._closed and self._error is None:
                self._available.clear()
                await self._available.wait()
            if self._error is not None:
                return
            if not self._items:
                return
            item = self._items.popleft()
            self._space.set()
            if isinstance(item, _Barrier):
                if not item.future.done():
                    item.future.set_result(None)
                continue
            try:
                result = self._send(item)
                if inspect.isawaitable(result):
                    await result
            except BaseException as exc:  # noqa: BLE001 - propagate all failures (incl. cancellation) to callers
                self._fail(exc)
                return

    def _fail(self, exc: BaseException) -> None:
        if self._error is None:
            self._error = exc
        pending = list(self._items)
        self._items.clear()
        self._available.set()
        self._space.set()
        for item in pending:
            if isinstance(item, _Barrier) and not item.future.done():
                item.future.set_exception(exc)

    async def _put(self, item: Any) -> None:
        while (
            self._maxsize > 0
            and len(self._items) >= self._maxsize
            and self._error is None
            and not self._closed
        ):
            self._space.clear()
            await self._space.wait()
        if self._error is not None:
            raise self._error
        if self._closed:
            raise RuntimeError("AsyncPipeQueue is closed")
        self._items.append(item)
        self._available.set()

    async def push(self, item: Any) -> None:
        self.start()
        await self._put(item)

    def push_nowait(self, item: Any) -> None:
        self.start()
        if self._maxsize > 0 and len(self._items) >= self._maxsize:
            raise asyncio.QueueFull
        self._items.append(item)
        self._available.set()

    async def flush_barrier(self, timeout: float | None = None) -> None:
        if self._closed:
            raise RuntimeError("AsyncPipeQueue is closed")
        if self._error is not None:
            raise self._error
        self.start()
        loop = asyncio.get_running_loop()
        future: asyncio.Future[None] = loop.create_future()
        await self._put(_Barrier(future))
        if timeout is None:
            await future
            return
        await asyncio.wait_for(future, timeout)

    async def close(self) -> None:
        self._closed = True
        self._available.set()
        self._space.set()
        worker = self._worker
        if worker is not None and not worker.done():
            with contextlib.suppress(BaseException):
                await worker


class AsyncTurnForwarder:
    """Serializes outgoing PluginTurnFrames and routes inbound host responses."""

    def __init__(
        self,
        write_frame: Callable[[harness_pb2.PluginTurnFrame], Awaitable[None] | None] | None = None,
        *,
        send: Callable[[harness_pb2.PluginTurnFrame], Awaitable[None] | None] | None = None,
        pre_flush_hook: Callable[[], Awaitable[None] | None] | None = None,
        host_tool_namespace: str = "",
        on_start_turn: Callable[[harness_pb2.StartTurnRequest], Awaitable[None] | None] | None = None,
        scrubber: Any | None = None,
        max_field_bytes: int = 0,
    ) -> None:
        writer = write_frame if write_frame is not None else send
        if writer is not None and not callable(writer) and hasattr(writer, "write"):
            writer = writer.write
        if writer is not None and not callable(writer):
            raise TypeError("write_frame must be callable or provide write()")
        self._write_frame = writer
        self.pre_flush_hook = pre_flush_hook
        self.host_tool_namespace = host_tool_namespace
        self.on_start_turn = on_start_turn
        self._scrubber = scrubber
        self._max_field_bytes = int(max_field_bytes)
        self._write_lock = asyncio.Lock()
        self._flush_lock = asyncio.Lock()
        self._hook_call_seq = 0
        self._hook_waiters: dict[str, asyncio.Future[Any]] = {}
        self._hook_order: deque[tuple[str, asyncio.Future[Any]]] = deque()
        self._host_waiters: dict[str, deque[_HostSlot]] = defaultdict(deque)
        self._anonymous_host_slots: deque[_HostSlot] = deque()
        self._queues: list[AsyncPipeQueue] = []
        self._background_tasks: set[asyncio.Task[Any]] = set()
        self._background_errors: list[BaseException] = []
        self._close_in_progress = False
        self._close_owner: asyncio.Task[Any] | None = None
        self._close_done = asyncio.Event()
        self._terminal_turns: set[str] = set()
        self._last_turn_result: harness_pb2.TurnResult | None = None
        self._host_input_error: RuntimeError | None = None

    def set_write_frame(self, write_frame: Callable[..., Any]) -> None:
        if not callable(write_frame) and hasattr(write_frame, "write"):
            write_frame = write_frame.write
        self._write_frame = write_frame

    def set_scrubber(
        self, scrubber: Any | None, max_field_bytes: int | None = None
    ) -> None:
        self._scrubber = scrubber
        if max_field_bytes is not None:
            self._max_field_bytes = int(max_field_bytes)

    def _next_hook_call_id(self) -> str:
        self._hook_call_seq += 1
        return f"hook-{self._hook_call_seq}-{uuid.uuid4().hex[:12]}"

    def _require_host_input_open(self) -> None:
        if self._host_input_error is not None:
            raise RuntimeError(str(self._host_input_error))

    async def send_frame(self, frame: harness_pb2.PluginTurnFrame) -> None:
        if not isinstance(frame, harness_pb2.PluginTurnFrame):
            frame = harness_pb2.PluginTurnFrame(event=frame)
        if self._scrubber is not None and frame.WhichOneof("payload") == "event":
            scrub_session_event(
                self._scrubber, frame.event, max_field_bytes=self._max_field_bytes
            )
        async with self._write_lock:
            if self._write_frame is None:
                raise RuntimeError("AsyncTurnForwarder has no write_frame callback")
            result = self._write_frame(frame)
            if inspect.isawaitable(result):
                await result
            if frame.WhichOneof("payload") == "turn_result":
                recorded = harness_pb2.TurnResult()
                recorded.CopyFrom(frame.turn_result)
                self._last_turn_result = recorded
                if recorded.turn_id:
                    self._terminal_turns.add(recorded.turn_id)

    async def emit_event(
        self,
        event: harness_pb2.SessionEvent | None = None,
        **kwargs: Any,
    ) -> harness_pb2.SessionEvent:
        if event is None:
            event = make_session_event(**kwargs)
        elif not isinstance(event, harness_pb2.SessionEvent):
            event = make_session_event(**(event or {}))
        frame = harness_pb2.PluginTurnFrame(event=event)
        await self.send_frame(frame)
        event.CopyFrom(frame.event)
        return event

    async def emit_model_step_started(self, **kwargs: Any) -> harness_pb2.SessionEvent:
        kwargs.setdefault("kind", harness_pb2.SESSION_EVENT_KIND_MODEL_STEP_STARTED)
        return await self.emit_event(**kwargs)

    model_step_started = emit_model_step_started

    def _new_hook_waiter(self, hook_call_id: str) -> asyncio.Future[Any]:
        future = asyncio.get_running_loop().create_future()
        self._hook_waiters[hook_call_id] = future
        self._hook_order.append((hook_call_id, future))
        return future

    def _drop_hook_waiter(self, hook_call_id: str, future: asyncio.Future[Any]) -> None:
        if self._hook_waiters.get(hook_call_id) is future:
            self._hook_waiters.pop(hook_call_id, None)
        with contextlib.suppress(ValueError):
            self._hook_order.remove((hook_call_id, future))

    async def observe_pre_tool(
        self,
        tool_name: str | harness_pb2.PreToolUseRequest = "",
        *,
        tool_call_id: str = "",
        arguments_json: bytes = b"",
        tool_category: int = harness_pb2.TOOL_CATEGORY_UNSPECIFIED,
        command_preview: str = "",
        channel: int = harness_pb2.OBSERVATION_CHANNEL_HOOK,
        subagent_id: str = "",
        timeout: float | None = None,
        **kwargs: Any,
    ) -> harness_pb2.PreToolUseDecision:
        self._require_host_input_open()
        if isinstance(tool_name, harness_pb2.PreToolUseRequest):
            request = harness_pb2.PreToolUseRequest()
            request.CopyFrom(tool_name)
        else:
            request = harness_pb2.PreToolUseRequest(
                tool_call_id=tool_call_id,
                tool_name=tool_name,
                arguments_json=arguments_json,
                tool_category=tool_category,
                command_preview=command_preview,
                channel=channel,
                subagent_id=subagent_id,
            )
        if not request.hook_call_id:
            request.hook_call_id = self._next_hook_call_id()
        hook_call_id = request.hook_call_id
        future = self._new_hook_waiter(hook_call_id)
        try:
            await self.send_frame(harness_pb2.PluginTurnFrame(pre_tool_use=request))
            if timeout is None:
                return await future
            return await asyncio.wait_for(future, timeout)
        finally:
            self._drop_hook_waiter(hook_call_id, future)

    async def observe_post_tool(
        self,
        tool_name: str | harness_pb2.PostToolUseRequest = "",
        *,
        tool_call_id: str = "",
        succeeded: bool = True,
        error_message: str = "",
        command_preview: str = "",
        exit_code: int = 0,
        has_exit_code: bool = False,
        channel: int = harness_pb2.OBSERVATION_CHANNEL_HOOK,
        subagent_id: str = "",
        arguments_json: bytes = b"",
        timeout: float | None = None,
        **kwargs: Any,
    ) -> harness_pb2.PostToolUseAck:
        self._require_host_input_open()
        if isinstance(tool_name, harness_pb2.PostToolUseRequest):
            request = harness_pb2.PostToolUseRequest()
            request.CopyFrom(tool_name)
        else:
            request = harness_pb2.PostToolUseRequest(
                tool_call_id=tool_call_id,
                tool_name=tool_name,
                succeeded=succeeded,
                error_message=error_message,
                command_preview=command_preview,
                exit_code=exit_code,
                has_exit_code=has_exit_code or bool(exit_code),
                channel=channel,
                subagent_id=subagent_id,
                arguments_json=arguments_json,
            )
        if not request.hook_call_id:
            request.hook_call_id = self._next_hook_call_id()
        hook_call_id = request.hook_call_id
        future = self._new_hook_waiter(hook_call_id)
        try:
            await self.send_frame(harness_pb2.PluginTurnFrame(post_tool_use=request))
            if timeout is None:
                return await future
            return await asyncio.wait_for(future, timeout)
        finally:
            self._drop_hook_waiter(hook_call_id, future)

    def _register_host_slot(self, tool_call_id: str) -> _HostSlot:
        slot = _HostSlot(asyncio.get_running_loop().create_future())
        if tool_call_id:
            self._host_waiters[tool_call_id].append(slot)
        else:
            self._anonymous_host_slots.append(slot)
        return slot

    def _remove_host_slot(self, tool_call_id: str, slot: _HostSlot) -> None:
        if tool_call_id:
            waiters = self._host_waiters.get(tool_call_id)
            if not waiters:
                return
            with contextlib.suppress(ValueError):
                waiters.remove(slot)
            if not waiters:
                self._host_waiters.pop(tool_call_id, None)
            return
        with contextlib.suppress(ValueError):
            self._anonymous_host_slots.remove(slot)

    async def invoke_host_tool(
        self,
        tool_name: str | harness_pb2.InvokeHostToolRequest = "",
        arguments_json: bytes = b"",
        tool_call_id: str = "",
        *,
        timeout: float | None = None,
        **kwargs: Any,
    ) -> harness_pb2.InvokeHostToolResponse:
        self._require_host_input_open()
        if isinstance(tool_name, harness_pb2.InvokeHostToolRequest):
            request = harness_pb2.InvokeHostToolRequest()
            request.CopyFrom(tool_name)
        else:
            request = harness_pb2.InvokeHostToolRequest(
                tool_call_id=tool_call_id,
                tool_name=tool_name,
                arguments_json=arguments_json,
            )
        key = request.tool_call_id
        slot = self._register_host_slot(key)
        sent = False
        try:
            await self.send_frame(harness_pb2.PluginTurnFrame(invoke_host_tool=request))
            sent = True
            if timeout is None:
                return await slot.future
            return await asyncio.wait_for(slot.future, timeout)
        finally:
            if not sent:
                self._remove_host_slot(key, slot)
                if not slot.future.done():
                    slot.future.cancel()

    async def finish_turn(
        self,
        result: harness_pb2.TurnResult | None = None,
        **kwargs: Any,
    ) -> harness_pb2.TurnResult:
        if result is None:
            payload = _filter_kwargs(_TURN_RESULT_FIELDS, kwargs)
            result = harness_pb2.TurnResult(**payload)
        await self.send_frame(harness_pb2.PluginTurnFrame(turn_result=result))
        return result

    async def send_flush_ack(self, flush_id: str) -> None:
        await self.send_frame(
            harness_pb2.PluginTurnFrame(flush_ack=harness_pb2.FlushAck(flush_id=flush_id))
        )

    def create_pipe_queue(self, *, name: str = "", maxsize: int = 0) -> AsyncPipeQueue:
        queue = AsyncPipeQueue(self.send_frame, name=name, maxsize=maxsize)
        self.register_pipe_queue(queue)
        return queue

    def register_pipe_queue(self, queue: AsyncPipeQueue) -> AsyncPipeQueue:
        if queue not in self._queues:
            self._queues.append(queue)
        return queue

    add_pipe_queue = register_pipe_queue
    register_queue = register_pipe_queue
    add_queue = register_pipe_queue

    def unregister_pipe_queue(self, queue: AsyncPipeQueue) -> None:
        with contextlib.suppress(ValueError):
            self._queues.remove(queue)

    unregister_queue = unregister_pipe_queue

    async def flush_barrier(self) -> None:
        async with self._flush_lock:
            if self.pre_flush_hook is not None:
                result = self.pre_flush_hook()
                if inspect.isawaitable(result):
                    await result
            queues = list(self._queues)
            if queues:
                await asyncio.gather(*(queue.flush_barrier() for queue in queues))

    async def _handle_flush_request(self, flush_id: str) -> None:
        await self.flush_barrier()
        await self.send_flush_ack(flush_id)

    def _resolve_hook(self, payload: Any) -> None:
        key = payload.hook_call_id
        future: asyncio.Future[Any] | None = None
        if key:
            future = self._hook_waiters.pop(key, None)
            if future is None:
                return
        else:
            while self._hook_order:
                pending_key, candidate = self._hook_order.popleft()
                if candidate.done():
                    continue
                if self._hook_waiters.get(pending_key) is candidate:
                    self._hook_waiters.pop(pending_key, None)
                    future = candidate
                    break
        if future is not None and not future.done():
            future.set_result(payload)

    def _resolve_host_tool(self, payload: Any) -> None:
        key = payload.tool_call_id
        slot: _HostSlot | None = None
        if key:
            waiters = self._host_waiters.get(key)
            if not waiters:
                return
            slot = waiters.popleft()
            if not waiters:
                self._host_waiters.pop(key, None)
        else:
            if not self._anonymous_host_slots:
                return
            slot = self._anonymous_host_slots.popleft()
        if not slot.future.done():
            slot.future.set_result(payload)

    async def _emit_start_turn_failure(self, turn_id: str, exc: BaseException) -> None:
        if turn_id and turn_id in self._terminal_turns:
            return
        if turn_id:
            self._terminal_turns.add(turn_id)
        detail = str(exc)
        message = (
            f"StartTurn callback failed: {detail}"
            if detail
            else f"StartTurn callback failed: {type(exc).__name__}"
        )
        result = harness_pb2.TurnResult(
            turn_id=turn_id,
            error=harness_pb2.ErrorDetail(
                category=harness_pb2.ERROR_CATEGORY_INTERNAL,
                message=message,
            ),
        )
        try:
            await self.finish_turn(result)
        except BaseException:
            if turn_id:
                self._terminal_turns.discard(turn_id)
            raise

    def _schedule_background(
        self,
        awaitable: Awaitable[Any],
        *,
        turn_id: str = "",
    ) -> None:
        async def _runner() -> None:
            token = _ACTIVE_CALLBACK_FORWARDERS.set(
                _ACTIVE_CALLBACK_FORWARDERS.get() | {id(self)}
            )
            try:
                try:
                    await awaitable
                except asyncio.CancelledError:
                    raise
                except Exception as exc:
                    try:
                        await self._emit_start_turn_failure(turn_id, exc)
                    except asyncio.CancelledError:
                        raise
                    except Exception as emit_exc:
                        logger.error("failed to emit failed TurnResult", exc_info=emit_exc)
                    raise
            finally:
                _ACTIVE_CALLBACK_FORWARDERS.reset(token)

        task = asyncio.get_running_loop().create_task(_runner(), name="nib-start-turn")
        self._background_tasks.add(task)
        task.add_done_callback(self._on_background_task_done)

    def _on_background_task_done(self, task: asyncio.Task[Any]) -> None:
        self._background_tasks.discard(task)
        if task.cancelled():
            return
        exc = task.exception()
        if exc is not None:
            self._background_errors.append(exc)
            logger.error("start-turn callback failed", exc_info=exc)

    @property
    def background_errors(self) -> tuple[BaseException, ...]:
        return tuple(self._background_errors)

    async def wait_background_tasks(self) -> None:
        while self._background_tasks:
            tasks = list(self._background_tasks)
            await asyncio.gather(*tasks, return_exceptions=True)
            for task in tasks:
                self._background_tasks.discard(task)
            await asyncio.sleep(0)

    async def handle_host_frame(self, frame_or_payload: Any) -> Any:
        """Route an inbound HostTurnFrame to its pending waiter or flush handler."""
        frame: Any = frame_or_payload
        payload: Any
        if isinstance(frame, harness_pb2.HostTurnFrame):
            which = frame.WhichOneof("payload")
            if which is None:
                raise ValueError("HostTurnFrame has no payload")
            payload = getattr(frame, which)
        else:
            payload = frame
        if isinstance(payload, harness_pb2.StartTurnRequest):
            if self.on_start_turn is not None:
                result = self.on_start_turn(payload)
                if inspect.isawaitable(result):
                    self._schedule_background(result, turn_id=payload.turn_id)
                    await asyncio.sleep(0)
            return None
        if isinstance(payload, (harness_pb2.PreToolUseDecision, harness_pb2.PostToolUseAck)):
            self._resolve_hook(payload)
            return None
        if isinstance(payload, harness_pb2.InvokeHostToolResponse):
            self._resolve_host_tool(payload)
            return None
        if isinstance(payload, harness_pb2.FlushRequest):
            await self._handle_flush_request(payload.flush_id)
            return None
        raise ValueError(f"unsupported host payload type {type(payload).__name__}")

    async def run_turn_stream(self, request_iterator: Any):
        """Yield outgoing frames while concurrently consuming inbound host frames."""
        outgoing: asyncio.Queue[harness_pb2.PluginTurnFrame] = asyncio.Queue()
        previous_writer = self._write_frame
        self._host_input_error = None

        async def stream_writer(frame: harness_pb2.PluginTurnFrame) -> None:
            if previous_writer is not None:
                result = previous_writer(frame)
                if inspect.isawaitable(result):
                    await result
            await outgoing.put(frame)

        async def read_host_frames() -> None:
            async for host_frame in request_iterator:
                await self.handle_host_frame(host_frame)
            error = RuntimeError("host turn stream ended")
            self._host_input_error = error
            self.fail_pending(error)

        self._write_frame = stream_writer
        reader_task = asyncio.get_running_loop().create_task(
            read_host_frames(), name="nib-turn-reader"
        )
        next_frame_task: asyncio.Task[harness_pb2.PluginTurnFrame] | None = None
        eof_handled = False
        try:
            while True:
                while not outgoing.empty():
                    frame = outgoing.get_nowait()
                    yield frame
                    if frame.WhichOneof("payload") == "turn_result":
                        await self.wait_background_tasks()
                        return

                if reader_task.done():
                    if reader_task.cancelled():
                        return
                    reader_exc = reader_task.exception()
                    if reader_exc is not None:
                        raise reader_exc
                    if not eof_handled:
                        eof_handled = True
                        error = RuntimeError("host turn stream ended")
                        self._host_input_error = error
                        self.fail_pending(error)

                if outgoing.empty():
                    for task in list(self._background_tasks):
                        if task.done() and not task.cancelled():
                            exc = task.exception()
                            if exc is not None:
                                raise exc

                active = [
                    task for task in list(self._background_tasks) if not task.done()
                ]
                if reader_task.done() and not active:
                    if outgoing.empty():
                        return
                    continue

                next_frame_task = asyncio.get_running_loop().create_task(outgoing.get())
                wait_set: set[asyncio.Task[Any]] = {next_frame_task, *active}
                if not reader_task.done():
                    wait_set.add(reader_task)
                done, _ = await asyncio.wait(
                    wait_set, return_when=asyncio.FIRST_COMPLETED
                )
                if next_frame_task in done:
                    frame = next_frame_task.result()
                    next_frame_task = None
                    yield frame
                    if frame.WhichOneof("payload") == "turn_result":
                        await self.wait_background_tasks()
                        return
                    continue
                next_frame_task.cancel()
                with contextlib.suppress(BaseException):
                    await next_frame_task
                next_frame_task = None
                if outgoing.empty():
                    for task in done:
                        if task in active and not task.cancelled():
                            exc = task.exception()
                            if exc is not None:
                                raise exc
        finally:
            if next_frame_task is not None and not next_frame_task.done():
                next_frame_task.cancel()
                with contextlib.suppress(BaseException):
                    await next_frame_task
            if not reader_task.done():
                reader_task.cancel()
            with contextlib.suppress(BaseException):
                await reader_task
            if self._write_frame is stream_writer:
                self._write_frame = previous_writer

    def fail_pending(self, exc: BaseException) -> None:
        pending: list[asyncio.Future[Any]] = []
        pending.extend(self._hook_waiters.values())
        for waiters in self._host_waiters.values():
            pending.extend(slot.future for slot in waiters)
        pending.extend(slot.future for slot in self._anonymous_host_slots)
        self._hook_waiters.clear()
        self._host_waiters.clear()
        self._anonymous_host_slots.clear()
        self._hook_order.clear()
        for future in pending:
            if not future.done():
                future.set_exception(exc)

    def cancel_pending(self) -> None:
        pending: list[asyncio.Future[Any]] = []
        pending.extend(self._hook_waiters.values())
        for waiters in self._host_waiters.values():
            pending.extend(slot.future for slot in waiters)
        pending.extend(slot.future for slot in self._anonymous_host_slots)
        self._hook_waiters.clear()
        self._host_waiters.clear()
        self._anonymous_host_slots.clear()
        self._hook_order.clear()
        for future in pending:
            if not future.done():
                future.cancel()

    async def close(self) -> None:
        if self._close_done.is_set():
            return
        current = asyncio.current_task()
        in_callback = id(self) in _ACTIVE_CALLBACK_FORWARDERS.get()
        if self._close_in_progress:
            if self._close_owner is current or in_callback:
                return
            await self._close_done.wait()
            return
        self._close_in_progress = True
        self._close_owner = current
        try:
            self.cancel_pending()
            tasks: list[asyncio.Task[Any]] = []
            if not in_callback:
                tasks = [
                    task
                    for task in list(self._background_tasks)
                    if task is not current and not task.done()
                ]
                for task in tasks:
                    task.cancel()
            if tasks:
                await asyncio.gather(*tasks, return_exceptions=True)
                for task in tasks:
                    self._background_tasks.discard(task)
            queues = list(self._queues)
            for queue in queues:
                await queue.close()
            self._queues.clear()
        finally:
            self._close_owner = None
            self._close_in_progress = False
            self._close_done.set()
