"""Watch, the change feed (TODO-3 item 193): a server-streaming RPC, so unlike every other method
it returns an iterator rather than a value."""

from __future__ import annotations

import asyncio

import grpc
import pytest

from hippocampus import AsyncHippocampus, errors
from hippocampus import client as client_module
from hippocampus._proto import hippocampus_pb2 as pb

EVENTS = [
    pb.WatchEvent(kind=pb.CALLBACK_KIND_MEMORY_STORED, items=[pb.WatchItem(id="m1", group="g")]),
    pb.WatchEvent(kind=pb.CALLBACK_KIND_MEMORY_FORGOTTEN, items=[pb.WatchItem(id="m1")], dropped=2),
]


def test_watch_yields_each_event_and_sends_the_kinds(client, service):
    service.responses["Watch"] = EVENTS

    events = list(client.watch(kinds=[pb.CALLBACK_KIND_MEMORY_STORED, pb.CALLBACK_KIND_MEMORY_FORGOTTEN]))

    assert [event.items[0].id for event in events] == ["m1", "m1"]
    assert events[1].dropped == 2
    assert list(service.requests["Watch"].kinds) == [
        pb.CALLBACK_KIND_MEMORY_STORED,
        pb.CALLBACK_KIND_MEMORY_FORGOTTEN,
    ]
    assert dict(service.metadata["Watch"]).get("hippocampus-client-version") is not None


def test_watch_translates_a_refusal(client, service):
    service.fail_with = (grpc.StatusCode.INVALID_ARGUMENT, "Watch does not carry MEMORIES_AT_RISK")

    with pytest.raises(errors.InvalidArgument):
        list(client.watch(kinds=[pb.CALLBACK_KIND_MEMORIES_AT_RISK]))


def test_watch_sends_a_resume(client, service):
    service.responses["Watch"] = [pb.WatchEvent(kind=pb.CALLBACK_KIND_MEMORY_STORED, seq=43)]

    events = list(client.watch(resume=True, after_seq=42))

    assert [event.seq for event in events] == [43]
    assert service.requests["Watch"].resume is True
    assert service.requests["Watch"].after_seq == 42


def test_watch_raises_out_of_range_for_an_expired_cursor(client, service):
    service.fail_with = (grpc.StatusCode.OUT_OF_RANGE, "the change log no longer holds seq 42")

    with pytest.raises(errors.OutOfRange):
        list(client.watch(resume=True, after_seq=42))


def test_async_watch_yields_each_event(server, service):
    service.responses["Watch"] = EVENTS

    async def scenario():
        async with AsyncHippocampus(server, timeout=10) as client:
            return [event async for event in client.watch()]

    events = asyncio.run(scenario())

    assert [event.kind for event in events] == [pb.CALLBACK_KIND_MEMORY_STORED, pb.CALLBACK_KIND_MEMORY_FORGOTTEN]


STORED = pb.CALLBACK_KIND_MEMORY_STORED


@pytest.fixture
def instant_reconnect(monkeypatch):
    monkeypatch.setattr(client_module, "_WATCH_RECONNECT_DELAY", 0.001)
    monkeypatch.setattr(client_module, "_WATCH_RECONNECT_MAX_DELAY", 0.001)


def follow_script():
    """A stream dropped after an event and a progress, one dropped before its first event, and one
    that delivers - each to be resumed from where the last left off."""

    return [
        (10, [pb.WatchEvent(kind=STORED, seq=11), pb.WatchEvent(seq=15, progress=True)], grpc.StatusCode.UNAVAILABLE),
        (15, [], grpc.StatusCode.UNAVAILABLE),
        (15, [pb.WatchEvent(kind=STORED, seq=16)], None),
    ]


def test_watch_follow_resumes_across_dropped_streams(client, service, instant_reconnect):
    service.responses["WatchStreams"] = follow_script()

    seen = []

    for event in client.watch(follow=True):
        seen.append(event.seq)

        if event.seq == 16:
            break

    assert seen == [11, 15, 16]
    assert [(r.resume, r.after_seq) for r in service.watch_requests] == [(False, 0), (True, 15), (True, 15)]


def test_watch_follow_stops_on_a_pruned_cursor(client, service, instant_reconnect):
    service.responses["WatchStreams"] = [(10, [], grpc.StatusCode.OUT_OF_RANGE)]

    with pytest.raises(errors.OutOfRange):
        list(client.watch(follow=True))

    assert len(service.watch_requests) == 1


def test_watch_follow_needs_the_change_log(client, service, instant_reconnect):
    service.responses["WatchStreams"] = [(None, [pb.WatchEvent(kind=STORED)], None)]

    with pytest.raises(errors.FailedPrecondition):
        list(client.watch(follow=True))


def test_async_watch_follow_resumes_across_dropped_streams(server, service, instant_reconnect):
    service.responses["WatchStreams"] = follow_script()

    async def scenario():
        seen = []

        async with AsyncHippocampus(server, timeout=10) as client:
            async for event in client.watch(follow=True):
                seen.append(event.seq)

                if event.seq == 16:
                    break

        return seen

    assert asyncio.run(scenario()) == [11, 15, 16]
    assert [(r.resume, r.after_seq) for r in service.watch_requests] == [(False, 0), (True, 15), (True, 15)]
