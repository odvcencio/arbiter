from __future__ import annotations

import asyncio
import inspect
from concurrent import futures
import threading
from types import SimpleNamespace

import grpc
import pytest
from google.protobuf import json_format

from arbiter.v1 import service_pb2, service_pb2_grpc
from arbiter_sdk import (
    AgentClient,
    ArbiterClient,
    AsyncAgentClient,
    AsyncArbiterClient,
    AsyncControlClient,
    AsyncRuntimeClient,
    ControlClient,
    OPERATOR_CONTRACT_VERSION,
    OperatorContractError,
    PRODUCT,
    RuntimeClient,
    assert_compatible_operator,
    inspect_operator_contract,
)
from arbiter_sdk.client import _normalize_metadata, _normalize_target, _to_struct


class _MockArbiterServicer(service_pb2_grpc.ArbiterServiceServicer):
    def __init__(self) -> None:
        self._lock = threading.Lock()
        self.fail_evaluate_attempts = 0
        self.evaluate_calls = 0
        self.fail_start_session = False
        self.start_session_calls = 0
        self.last_metadata: list[tuple[str, str]] = []
        self.closed_sessions: list[str] = []

    def _record_metadata(self, context: grpc.ServicerContext) -> None:
        self.last_metadata = [(k, v) for k, v in context.invocation_metadata()]

    def EvaluateRules(
        self,
        request: service_pb2.EvaluateRulesRequest,
        context: grpc.ServicerContext,
    ) -> service_pb2.EvaluateRulesResponse:
        with self._lock:
            self._record_metadata(context)
            self.evaluate_calls += 1
            if self.fail_evaluate_attempts > 0:
                self.fail_evaluate_attempts -= 1
                context.abort(grpc.StatusCode.UNAVAILABLE, "transient unavailable")
        ctx_dict = json_format.MessageToDict(request.context)
        return service_pb2.EvaluateRulesResponse(
            matched=[
                service_pb2.RuleMatch(
                    name="allow_vip",
                    priority=10,
                    action="Allow",
                    params=_to_struct(
                        {
                            "bundle": request.bundle_name or request.bundle_id,
                            "request_id": request.request_id,
                            "score": ctx_dict.get("score", 0),
                        }
                    ),
                )
            ]
        )

    def ResolveFlag(
        self,
        request: service_pb2.ResolveFlagRequest,
        context: grpc.ServicerContext,
    ) -> service_pb2.ResolveFlagResponse:
        with self._lock:
            self._record_metadata(context)
        return service_pb2.ResolveFlagResponse(
            variant="treatment",
            values=_to_struct({"flag_key": request.flag_key, "enabled": True}),
            is_default=False,
            reason="matched_rule",
        )

    def StartSession(
        self,
        request: service_pb2.StartSessionRequest,
        context: grpc.ServicerContext,
    ) -> service_pb2.StartSessionResponse:
        with self._lock:
            self._record_metadata(context)
            self.start_session_calls += 1
            if self.fail_start_session:
                context.abort(grpc.StatusCode.UNAVAILABLE, "mutation transport error")
        return service_pb2.StartSessionResponse(
            session_id=f"sess-{len(request.facts)}",
            expert_rule_count=2,
        )

    def RunSession(
        self,
        request: service_pb2.RunSessionRequest,
        context: grpc.ServicerContext,
    ) -> service_pb2.RunSessionResponse:
        with self._lock:
            self._record_metadata(context)
        return service_pb2.RunSessionResponse(
            outcomes=[
                service_pb2.ExpertOutcome(
                    rule="escalate",
                    name="Escalate",
                    params=_to_struct({"session_id": request.session_id, "request_id": request.request_id}),
                )
            ],
            stop_reason="quiescent",
            rounds=1,
            mutations=1,
        )

    def CloseSession(
        self,
        request: service_pb2.CloseSessionRequest,
        context: grpc.ServicerContext,
    ) -> service_pb2.CloseSessionResponse:
        with self._lock:
            self._record_metadata(context)
            self.closed_sessions.append(request.session_id)
        return service_pb2.CloseSessionResponse()

    def WatchBundles(
        self,
        request: service_pb2.WatchBundlesRequest,
        context: grpc.ServicerContext,
    ):
        with self._lock:
            self._record_metadata(context)
        names = list(request.names) or ["checkout"]
        for idx, name in enumerate(names, start=1):
            yield service_pb2.BundleEvent(
                type=service_pb2.BUNDLE_EVENT_TYPE_SNAPSHOT,
                name=name,
                bundle=service_pb2.BundleSummary(
                    bundle_id=f"b-{idx}",
                    name=name,
                    active=request.active_only,
                ),
            )


class _MockControlServicer(service_pb2_grpc.ControlServiceServicer):
    def __init__(self, product: str = PRODUCT, contract_version: str = OPERATOR_CONTRACT_VERSION) -> None:
        self.product = product
        self.contract_version = contract_version

    def GetControlStatus(
        self,
        request: service_pb2.GetControlStatusRequest,
        context: grpc.ServicerContext,
    ) -> service_pb2.GetControlStatusResponse:
        return service_pb2.GetControlStatusResponse(
            operator=service_pb2.OperatorIdentity(
                product=self.product,
                build_version="1.17.0",
                operator_contract_version=self.contract_version,
            )
        )


@pytest.fixture()
def loopback_server():
    servicer = _MockArbiterServicer()
    control_servicer = _MockControlServicer()
    server = grpc.server(futures.ThreadPoolExecutor(max_workers=4))
    service_pb2_grpc.add_ArbiterServiceServicer_to_server(servicer, server)
    service_pb2_grpc.add_ControlServiceServicer_to_server(control_servicer, server)
    port = server.add_insecure_port("127.0.0.1:0")
    server.start()
    try:
        yield f"127.0.0.1:{port}", servicer, control_servicer
    finally:
        server.stop(grace=0)


def test_normalize_target() -> None:
    assert _normalize_target("https://arbiter.internal:443", None) == ("arbiter.internal:443", True)
    assert _normalize_target("grpcs://arbiter.internal:443", False) == ("arbiter.internal:443", True)
    assert _normalize_target("http://127.0.0.1:8081", None) == ("127.0.0.1:8081", False)
    assert _normalize_target("grpc://127.0.0.1:8081", True) == ("127.0.0.1:8081", False)
    assert _normalize_target("127.0.0.1:8081", None) == ("127.0.0.1:8081", False)
    assert _normalize_target("127.0.0.1:8081", True) == ("127.0.0.1:8081", True)


def test_normalize_metadata() -> None:
    assert _normalize_metadata(None, None) == ()
    assert _normalize_metadata(None, "secret") == (("authorization", "Bearer secret"),)
    assert _normalize_metadata({"x-tenant": 42}, "secret") == (
        ("authorization", "Bearer secret"),
        ("x-tenant", "42"),
    )
    assert _normalize_metadata([("x-a", "1"), ("x-b", 2)], None) == (("x-a", "1"), ("x-b", "2"))


def test_to_struct() -> None:
    empty = _to_struct(None)
    assert json_format.MessageToDict(empty) == {}
    populated = _to_struct({"user": {"score": 720, "tags": ["vip"]}})
    assert json_format.MessageToDict(populated) == {"user": {"score": 720.0, "tags": ["vip"]}}


def test_operator_contract_helpers() -> None:
    valid_identity = service_pb2.OperatorIdentity(
        product=PRODUCT,
        build_version="1.17.0",
        operator_contract_version=OPERATOR_CONTRACT_VERSION,
    )
    valid_response = SimpleNamespace(operator=valid_identity)

    report = inspect_operator_contract(valid_response)
    assert report["available"] is True
    assert report["compatible"] is True
    assert report["build_version"] == "1.17.0"
    assert assert_compatible_operator(valid_response)["compatible"] is True

    empty_report = inspect_operator_contract(SimpleNamespace(operator=service_pb2.OperatorIdentity()))
    assert empty_report["available"] is False
    assert empty_report["compatible"] is False
    with pytest.raises(OperatorContractError) as empty_exc:
        assert_compatible_operator(SimpleNamespace(operator=service_pb2.OperatorIdentity()))
    assert empty_exc.value.report["reason"] == "operator identity unavailable"

    wrong_product = service_pb2.OperatorIdentity(
        product="other",
        build_version="1.17.0",
        operator_contract_version=OPERATOR_CONTRACT_VERSION,
    )
    with pytest.raises(OperatorContractError) as prod_exc:
        assert_compatible_operator(wrong_product)
    assert "expected product=arbiter" in str(prod_exc.value)
    assert prod_exc.value.report["compatible"] is False

    wrong_contract = service_pb2.OperatorIdentity(
        product=PRODUCT,
        build_version="1.17.0",
        operator_contract_version="operator.v99",
    )
    with pytest.raises(OperatorContractError) as ver_exc:
        assert_compatible_operator(wrong_contract)
    assert "operator_contract_version=operator.v99" in str(ver_exc.value)


def test_client_api_parity() -> None:
    pairs = [
        (ArbiterClient, AsyncArbiterClient),
        (RuntimeClient, AsyncRuntimeClient),
        (AgentClient, AsyncAgentClient),
        (ControlClient, AsyncControlClient),
    ]
    for sync_cls, async_cls in pairs:
        sync_methods = {
            name
            for name, member in inspect.getmembers(sync_cls, predicate=inspect.isfunction)
            if not name.startswith("_")
        }
        async_methods = {
            name
            for name, member in inspect.getmembers(async_cls, predicate=inspect.isfunction)
            if not name.startswith("_")
        }
        assert sync_methods == async_methods
        assert inspect.signature(sync_cls.__init__).parameters.keys() == inspect.signature(
            async_cls.__init__
        ).parameters.keys()
        for name in sync_methods:
            assert inspect.signature(getattr(sync_cls, name)).parameters.keys() == inspect.signature(
                getattr(async_cls, name)
            ).parameters.keys()


def test_sync_client_loopback(loopback_server) -> None:
    target, servicer, control_servicer = loopback_server
    with ArbiterClient(
        f"http://{target}",
        token="sync-tok",
        initial_backoff=0.005,
        max_backoff=0.01,
    ) as client:
        eval_resp = client.evaluate_rules(
            bundle_name="checkout",
            context={"score": 750},
            request_id="req-sync-1",
        )
        assert len(eval_resp.matched) == 1
        assert eval_resp.matched[0].action == "Allow"
        assert ("authorization", "Bearer sync-tok") in servicer.last_metadata

        flag_resp = client.resolve_flag("new_checkout", bundle_name="checkout")
        assert flag_resp.variant == "treatment"
        assert json_format.MessageToDict(flag_resp.values)["flag_key"] == "new_checkout"

        sess = client.start_session(
            bundle_name="fraud",
            facts=[{"type": "Order", "key": "ord-1", "fields": {"amount": 500}}],
        )
        assert sess.session_id == "sess-1"
        run_resp = client.run_session(sess.session_id, request_id="run-1")
        assert run_resp.stop_reason == "quiescent"
        assert run_resp.outcomes[0].name == "Escalate"
        client.close_session(sess.session_id)
        assert "sess-1" in servicer.closed_sessions

        servicer.fail_evaluate_attempts = 2
        before = servicer.evaluate_calls
        retried = client.evaluate_rules(bundle_name="checkout", request_id="req-sync-retry")
        assert len(retried.matched) == 1
        assert servicer.evaluate_calls - before == 3

        servicer.fail_start_session = True
        calls_before = servicer.start_session_calls
        with pytest.raises(grpc.RpcError) as exc_info:
            client.start_session(bundle_name="fraud")
        assert exc_info.value.code() == grpc.StatusCode.UNAVAILABLE
        assert servicer.start_session_calls - calls_before == 1
        servicer.fail_start_session = False

        events = list(client.watch_bundles(names=["alpha", "beta"], active_only=True))
        assert [e.name for e in events] == ["alpha", "beta"]
        assert all(e.bundle.active for e in events)

    with ControlClient(target, require_operator_contract=True) as control:
        status = control.get_control_status()
        assert status.operator.product == PRODUCT
        control_servicer.product = "mismatch"
        with pytest.raises(OperatorContractError):
            control.get_control_status()


def test_async_client_loopback(loopback_server) -> None:
    target, servicer, control_servicer = loopback_server
    control_servicer.product = PRODUCT

    async def exercise() -> None:
        async with AsyncArbiterClient(
            f"http://{target}",
            token="async-tok",
            initial_backoff=0.005,
            max_backoff=0.01,
        ) as client:
            eval_resp = await client.evaluate_rules(
                bundle_name="checkout",
                context={"score": 810},
                request_id="req-async-1",
            )
            assert len(eval_resp.matched) == 1
            assert eval_resp.matched[0].action == "Allow"
            assert ("authorization", "Bearer async-tok") in servicer.last_metadata

            flag_resp = await client.resolve_flag("new_checkout", bundle_name="checkout")
            assert flag_resp.variant == "treatment"
            assert json_format.MessageToDict(flag_resp.values)["flag_key"] == "new_checkout"

            sess = await client.start_session(
                bundle_name="fraud",
                facts=[
                    {"type": "Order", "key": "ord-1", "fields": {"amount": 500}},
                    {"type": "Account", "key": "acc-1", "fields": {"tier": "vip"}},
                ],
            )
            assert sess.session_id == "sess-2"
            run_resp = await client.run_session(sess.session_id, request_id="run-async-1")
            assert run_resp.stop_reason == "quiescent"
            assert run_resp.outcomes[0].name == "Escalate"
            await client.close_session(sess.session_id)
            assert "sess-2" in servicer.closed_sessions

            servicer.fail_evaluate_attempts = 2
            before = servicer.evaluate_calls
            retried = await client.evaluate_rules(bundle_name="checkout", request_id="req-async-retry")
            assert len(retried.matched) == 1
            assert servicer.evaluate_calls - before == 3

            servicer.fail_start_session = True
            calls_before = servicer.start_session_calls
            with pytest.raises(grpc.RpcError) as exc_info:
                await client.start_session(bundle_name="fraud")
            assert exc_info.value.code() == grpc.StatusCode.UNAVAILABLE
            assert servicer.start_session_calls - calls_before == 1
            servicer.fail_start_session = False

            streamed = []
            async for event in client.watch_bundles(names=["gamma", "delta"], active_only=True):
                streamed.append(event)
            assert [e.name for e in streamed] == ["gamma", "delta"]
            assert all(e.bundle.active for e in streamed)

        async with AsyncControlClient(target, require_operator_contract=True) as control:
            status = await control.get_control_status()
            assert status.operator.product == PRODUCT
            control_servicer.product = "mismatch"
            with pytest.raises(OperatorContractError):
                await control.get_control_status()

    asyncio.run(exercise())
