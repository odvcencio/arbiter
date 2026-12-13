from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Mapping, Sequence
from typing import Any, TypeVar

import grpc
from google.protobuf import wrappers_pb2

from arbiter.v1 import service_pb2, service_pb2_grpc

from .client import (
    OPERATOR_CONTRACT_VERSION,
    PRODUCT,
    _DEFAULT_RETRYABLE_CODES,
    _normalize_metadata,
    _normalize_target,
    _to_struct,
    assert_compatible_operator,
    inspect_operator_contract,
)

_TClient = TypeVar("_TClient", bound="_BaseAsyncClient")


def _to_expert_facts(facts: Sequence[Mapping[str, Any]] | None) -> list[service_pb2.ExpertFact]:
    return [
        service_pb2.ExpertFact(
            type=str(fact["type"]),
            key=str(fact["key"]),
            fields=_to_struct(fact.get("fields")),
        )
        for fact in (facts or [])
    ]


async def _iterate_stream(call: Any) -> AsyncIterator[Any]:
    try:
        async for event in call:
            yield event
    finally:
        cancel = getattr(call, "cancel", None)
        if callable(cancel):
            cancel()


class _BaseAsyncClient:
    """Shared channel, metadata, and retry plumbing for async gRPC clients."""

    def __init__(
        self,
        target: str,
        *,
        channel: grpc.aio.Channel | None = None,
        options: Sequence[tuple[str, Any]] = (),
        token: str | None = None,
        metadata: Mapping[str, Any] | Sequence[tuple[str, Any]] | None = None,
        secure: bool | None = None,
        root_certificates: bytes | None = None,
        private_key: bytes | None = None,
        certificate_chain: bytes | None = None,
        server_name_override: str | None = None,
        retry_attempts: int = 3,
        initial_backoff: float = 0.1,
        max_backoff: float = 1.0,
        backoff_multiplier: float = 2.0,
        retryable_status_codes: Sequence[grpc.StatusCode] = _DEFAULT_RETRYABLE_CODES,
    ) -> None:
        self._metadata = _normalize_metadata(metadata, token)
        self._retry_attempts = max(1, retry_attempts)
        self._initial_backoff = max(0.0, initial_backoff)
        self._max_backoff = max(self._initial_backoff, max_backoff)
        self._backoff_multiplier = max(1.0, backoff_multiplier)
        self._retryable_status_codes = tuple(retryable_status_codes)
        if channel is None:
            secure = secure if secure is not None else bool(
                root_certificates or private_key or certificate_chain or server_name_override
            )
            normalized_target, use_tls = _normalize_target(target, secure)
            channel_options = list(options)
            if server_name_override:
                channel_options.append(("grpc.ssl_target_name_override", server_name_override))
                channel_options.append(("grpc.default_authority", server_name_override))
            if use_tls:
                credentials = grpc.ssl_channel_credentials(
                    root_certificates=root_certificates,
                    private_key=private_key,
                    certificate_chain=certificate_chain,
                )
                self._channel = grpc.aio.secure_channel(
                    normalized_target,
                    credentials,
                    options=tuple(channel_options),
                )
            else:
                self._channel = grpc.aio.insecure_channel(
                    normalized_target,
                    options=tuple(channel_options),
                )
        else:
            self._channel = channel
        self._owns_channel = channel is None

    async def close(self) -> None:
        if self._owns_channel:
            await self._channel.close()

    async def __aenter__(self: _TClient) -> _TClient:
        return self

    async def __aexit__(self, *_: object) -> None:
        await self.close()

    async def _invoke(self, rpc: Any, request: Any) -> Any:
        backoff = self._initial_backoff
        for attempt in range(1, self._retry_attempts + 1):
            try:
                return await rpc(request, metadata=self._metadata or None)
            except grpc.RpcError as exc:
                if attempt >= self._retry_attempts or exc.code() not in self._retryable_status_codes:
                    raise
                if backoff > 0:
                    await asyncio.sleep(backoff)
                backoff = min(self._max_backoff, backoff * self._backoff_multiplier)
        raise RuntimeError("exhausted retries")

    async def _invoke_once(self, rpc: Any, request: Any) -> Any:
        return await rpc(request, metadata=self._metadata or None)


class _BaseAsyncOperatorClient(_BaseAsyncClient):
    """Shared operator-contract enforcement for Runtime, Agent, and Control async clients."""

    def __init__(
        self,
        target: str,
        *,
        channel: grpc.aio.Channel | None = None,
        options: Sequence[tuple[str, Any]] = (),
        token: str | None = None,
        metadata: Mapping[str, Any] | Sequence[tuple[str, Any]] | None = None,
        secure: bool | None = None,
        root_certificates: bytes | None = None,
        private_key: bytes | None = None,
        certificate_chain: bytes | None = None,
        server_name_override: str | None = None,
        retry_attempts: int = 3,
        initial_backoff: float = 0.1,
        max_backoff: float = 1.0,
        backoff_multiplier: float = 2.0,
        retryable_status_codes: Sequence[grpc.StatusCode] = _DEFAULT_RETRYABLE_CODES,
        require_operator_contract: bool = False,
        expected_product: str = PRODUCT,
        expected_operator_contract_version: str = OPERATOR_CONTRACT_VERSION,
    ) -> None:
        super().__init__(
            target,
            channel=channel,
            options=options,
            token=token,
            metadata=metadata,
            secure=secure,
            root_certificates=root_certificates,
            private_key=private_key,
            certificate_chain=certificate_chain,
            server_name_override=server_name_override,
            retry_attempts=retry_attempts,
            initial_backoff=initial_backoff,
            max_backoff=max_backoff,
            backoff_multiplier=backoff_multiplier,
            retryable_status_codes=retryable_status_codes,
        )
        self._require_operator_contract = require_operator_contract
        self._expected_product = expected_product
        self._expected_operator_contract_version = expected_operator_contract_version

    def _enforce_operator_contract(self, response: Any) -> Any:
        if self._require_operator_contract:
            assert_compatible_operator(
                response,
                expected_product=self._expected_product,
                expected_operator_contract_version=self._expected_operator_contract_version,
            )
        return response

    def inspect_operator_contract(self, source: Any) -> dict[str, Any]:
        return inspect_operator_contract(
            source,
            expected_product=self._expected_product,
            expected_operator_contract_version=self._expected_operator_contract_version,
        )


class AsyncArbiterClient(_BaseAsyncClient):
    """Async gRPC client for ArbiterService."""

    def __init__(
        self,
        target: str,
        *,
        channel: grpc.aio.Channel | None = None,
        options: Sequence[tuple[str, Any]] = (),
        token: str | None = None,
        metadata: Mapping[str, Any] | Sequence[tuple[str, Any]] | None = None,
        secure: bool | None = None,
        root_certificates: bytes | None = None,
        private_key: bytes | None = None,
        certificate_chain: bytes | None = None,
        server_name_override: str | None = None,
        retry_attempts: int = 3,
        initial_backoff: float = 0.1,
        max_backoff: float = 1.0,
        backoff_multiplier: float = 2.0,
        retryable_status_codes: Sequence[grpc.StatusCode] = _DEFAULT_RETRYABLE_CODES,
    ) -> None:
        super().__init__(
            target,
            channel=channel,
            options=options,
            token=token,
            metadata=metadata,
            secure=secure,
            root_certificates=root_certificates,
            private_key=private_key,
            certificate_chain=certificate_chain,
            server_name_override=server_name_override,
            retry_attempts=retry_attempts,
            initial_backoff=initial_backoff,
            max_backoff=max_backoff,
            backoff_multiplier=backoff_multiplier,
            retryable_status_codes=retryable_status_codes,
        )
        self.stub = service_pb2_grpc.ArbiterServiceStub(self._channel)

    async def publish_bundle(self, name: str, source: str | bytes) -> service_pb2.PublishBundleResponse:
        payload = source.encode("utf-8") if isinstance(source, str) else source
        return await self._invoke_once(
            self.stub.PublishBundle,
            service_pb2.PublishBundleRequest(name=name, source=payload),
        )

    async def list_bundles(self, *, name: str = "") -> service_pb2.ListBundlesResponse:
        return await self._invoke(self.stub.ListBundles, service_pb2.ListBundlesRequest(name=name))

    async def activate_bundle(self, name: str, bundle_id: str) -> service_pb2.ActivateBundleResponse:
        return await self._invoke_once(
            self.stub.ActivateBundle,
            service_pb2.ActivateBundleRequest(name=name, bundle_id=bundle_id),
        )

    async def rollback_bundle(self, name: str) -> service_pb2.RollbackBundleResponse:
        return await self._invoke_once(
            self.stub.RollbackBundle,
            service_pb2.RollbackBundleRequest(name=name),
        )

    async def get_bundle(self, *, bundle_id: str = "", bundle_name: str = "") -> service_pb2.GetBundleResponse:
        return await self._invoke(
            self.stub.GetBundle,
            service_pb2.GetBundleRequest(bundle_id=bundle_id, bundle_name=bundle_name),
        )

    async def watch_bundles(
        self,
        *,
        names: Sequence[str] = (),
        active_only: bool = False,
    ) -> AsyncIterator[service_pb2.BundleEvent]:
        stream = self.stub.WatchBundles(
            service_pb2.WatchBundlesRequest(names=list(names), active_only=active_only),
            metadata=self._metadata or None,
        )
        async for event in _iterate_stream(stream):
            yield event

    async def get_overrides(self, *, bundle_id: str = "", bundle_name: str = "") -> service_pb2.GetOverridesResponse:
        return await self._invoke(
            self.stub.GetOverrides,
            service_pb2.GetOverridesRequest(bundle_id=bundle_id, bundle_name=bundle_name),
        )

    async def watch_overrides(self, *, bundle_id: str) -> AsyncIterator[service_pb2.OverrideEvent]:
        stream = self.stub.WatchOverrides(
            service_pb2.WatchOverridesRequest(bundle_id=bundle_id),
            metadata=self._metadata or None,
        )
        async for event in _iterate_stream(stream):
            yield event

    async def evaluate_rules(
        self,
        *,
        bundle_id: str = "",
        bundle_name: str = "",
        context: Mapping[str, Any] | None = None,
        request_id: str = "",
    ) -> service_pb2.EvaluateRulesResponse:
        return await self._invoke(
            self.stub.EvaluateRules,
            service_pb2.EvaluateRulesRequest(
                bundle_id=bundle_id,
                bundle_name=bundle_name,
                context=_to_struct(context),
                request_id=request_id,
            ),
        )

    async def resolve_flag(
        self,
        flag_key: str,
        *,
        bundle_id: str = "",
        bundle_name: str = "",
        context: Mapping[str, Any] | None = None,
        request_id: str = "",
    ) -> service_pb2.ResolveFlagResponse:
        return await self._invoke(
            self.stub.ResolveFlag,
            service_pb2.ResolveFlagRequest(
                bundle_id=bundle_id,
                bundle_name=bundle_name,
                flag_key=flag_key,
                context=_to_struct(context),
                request_id=request_id,
            ),
        )

    async def evaluate_strategy(
        self,
        strategy_name: str,
        *,
        bundle_id: str = "",
        bundle_name: str = "",
        context: Mapping[str, Any] | None = None,
        request_id: str = "",
    ) -> service_pb2.EvaluateStrategyResponse:
        return await self._invoke(
            self.stub.EvaluateStrategy,
            service_pb2.EvaluateStrategyRequest(
                bundle_id=bundle_id,
                bundle_name=bundle_name,
                strategy_name=strategy_name,
                context=_to_struct(context),
                request_id=request_id,
            ),
        )

    async def start_session(
        self,
        *,
        bundle_id: str = "",
        bundle_name: str = "",
        envelope: Mapping[str, Any] | None = None,
        facts: Sequence[Mapping[str, Any]] | None = None,
    ) -> service_pb2.StartSessionResponse:
        return await self._invoke_once(
            self.stub.StartSession,
            service_pb2.StartSessionRequest(
                bundle_id=bundle_id,
                bundle_name=bundle_name,
                envelope=_to_struct(envelope),
                facts=_to_expert_facts(facts),
            ),
        )

    async def run_session(self, session_id: str, *, request_id: str = "") -> service_pb2.RunSessionResponse:
        return await self._invoke_once(
            self.stub.RunSession,
            service_pb2.RunSessionRequest(session_id=session_id, request_id=request_id),
        )

    async def assert_facts(
        self,
        session_id: str,
        facts: Sequence[Mapping[str, Any]],
    ) -> service_pb2.AssertFactsResponse:
        return await self._invoke_once(
            self.stub.AssertFacts,
            service_pb2.AssertFactsRequest(session_id=session_id, facts=_to_expert_facts(facts)),
        )

    async def retract_facts(
        self,
        session_id: str,
        facts: Sequence[Mapping[str, Any]],
    ) -> service_pb2.RetractFactsResponse:
        items = [service_pb2.FactRef(type=str(fact["type"]), key=str(fact["key"])) for fact in facts]
        return await self._invoke_once(
            self.stub.RetractFacts,
            service_pb2.RetractFactsRequest(session_id=session_id, facts=items),
        )

    async def get_session_arbitrace(self, session_id: str) -> service_pb2.GetSessionArbitraceResponse:
        return await self._invoke(
            self.stub.GetSessionArbitrace,
            service_pb2.GetSessionArbitraceRequest(session_id=session_id),
        )

    async def close_session(self, session_id: str) -> service_pb2.CloseSessionResponse:
        return await self._invoke_once(
            self.stub.CloseSession,
            service_pb2.CloseSessionRequest(session_id=session_id),
        )

    async def set_rule_override(
        self,
        bundle_id: str,
        rule_name: str,
        *,
        kill_switch: bool | None = None,
        rollout: int | None = None,
    ) -> service_pb2.SetRuleOverrideResponse:
        request = service_pb2.SetRuleOverrideRequest(bundle_id=bundle_id, rule_name=rule_name)
        if kill_switch is not None:
            request.kill_switch.CopyFrom(wrappers_pb2.BoolValue(value=kill_switch))
        if rollout is not None:
            request.rollout.CopyFrom(wrappers_pb2.UInt32Value(value=rollout))
        return await self._invoke_once(self.stub.SetRuleOverride, request)

    async def set_flag_override(
        self,
        bundle_id: str,
        flag_key: str,
        *,
        kill_switch: bool | None = None,
    ) -> service_pb2.SetFlagOverrideResponse:
        request = service_pb2.SetFlagOverrideRequest(bundle_id=bundle_id, flag_key=flag_key)
        if kill_switch is not None:
            request.kill_switch.CopyFrom(wrappers_pb2.BoolValue(value=kill_switch))
        return await self._invoke_once(self.stub.SetFlagOverride, request)

    async def set_flag_rule_override(
        self,
        bundle_id: str,
        flag_key: str,
        rule_index: int,
        *,
        rollout: int | None = None,
    ) -> service_pb2.SetFlagRuleOverrideResponse:
        request = service_pb2.SetFlagRuleOverrideRequest(
            bundle_id=bundle_id,
            flag_key=flag_key,
            rule_index=rule_index,
        )
        if rollout is not None:
            request.rollout.CopyFrom(wrappers_pb2.UInt32Value(value=rollout))
        return await self._invoke_once(self.stub.SetFlagRuleOverride, request)

    async def set_strategy_override(
        self,
        bundle_id: str,
        strategy_name: str,
        candidate_label: str,
        *,
        kill_switch: bool | None = None,
        rollout: int | None = None,
    ) -> service_pb2.SetStrategyOverrideResponse:
        request = service_pb2.SetStrategyOverrideRequest(
            bundle_id=bundle_id,
            strategy_name=strategy_name,
            candidate_label=candidate_label,
        )
        if kill_switch is not None:
            request.kill_switch.CopyFrom(wrappers_pb2.BoolValue(value=kill_switch))
        if rollout is not None:
            request.rollout.CopyFrom(wrappers_pb2.UInt32Value(value=rollout))
        return await self._invoke_once(self.stub.SetStrategyOverride, request)


class AsyncRuntimeClient(_BaseAsyncOperatorClient):
    """Async gRPC client for RuntimeService."""

    def __init__(
        self,
        target: str,
        *,
        channel: grpc.aio.Channel | None = None,
        options: Sequence[tuple[str, Any]] = (),
        token: str | None = None,
        metadata: Mapping[str, Any] | Sequence[tuple[str, Any]] | None = None,
        secure: bool | None = None,
        root_certificates: bytes | None = None,
        private_key: bytes | None = None,
        certificate_chain: bytes | None = None,
        server_name_override: str | None = None,
        retry_attempts: int = 3,
        initial_backoff: float = 0.1,
        max_backoff: float = 1.0,
        backoff_multiplier: float = 2.0,
        retryable_status_codes: Sequence[grpc.StatusCode] = _DEFAULT_RETRYABLE_CODES,
        require_operator_contract: bool = False,
        expected_product: str = PRODUCT,
        expected_operator_contract_version: str = OPERATOR_CONTRACT_VERSION,
    ) -> None:
        super().__init__(
            target,
            channel=channel,
            options=options,
            token=token,
            metadata=metadata,
            secure=secure,
            root_certificates=root_certificates,
            private_key=private_key,
            certificate_chain=certificate_chain,
            server_name_override=server_name_override,
            retry_attempts=retry_attempts,
            initial_backoff=initial_backoff,
            max_backoff=max_backoff,
            backoff_multiplier=backoff_multiplier,
            retryable_status_codes=retryable_status_codes,
            require_operator_contract=require_operator_contract,
            expected_product=expected_product,
            expected_operator_contract_version=expected_operator_contract_version,
        )
        self.stub = service_pb2_grpc.RuntimeServiceStub(self._channel)

    async def get_runtime_capabilities(self) -> service_pb2.GetRuntimeCapabilitiesResponse:
        return self._enforce_operator_contract(
            await self._invoke(
                self.stub.GetRuntimeCapabilities,
                service_pb2.GetRuntimeCapabilitiesRequest(),
            )
        )

    async def get_runtime_status(self) -> service_pb2.GetRuntimeStatusResponse:
        return self._enforce_operator_contract(
            await self._invoke(
                self.stub.GetRuntimeStatus,
                service_pb2.GetRuntimeStatusRequest(),
            )
        )

    async def get_status_issue_catalog(self) -> service_pb2.GetStatusIssueCatalogResponse:
        return self._enforce_operator_contract(
            await self._invoke(
                self.stub.GetStatusIssueCatalog,
                service_pb2.GetStatusIssueCatalogRequest(),
            )
        )


class AsyncAgentClient(_BaseAsyncOperatorClient):
    """Async gRPC client for AgentService."""

    def __init__(
        self,
        target: str,
        *,
        channel: grpc.aio.Channel | None = None,
        options: Sequence[tuple[str, Any]] = (),
        token: str | None = None,
        metadata: Mapping[str, Any] | Sequence[tuple[str, Any]] | None = None,
        secure: bool | None = None,
        root_certificates: bytes | None = None,
        private_key: bytes | None = None,
        certificate_chain: bytes | None = None,
        server_name_override: str | None = None,
        retry_attempts: int = 3,
        initial_backoff: float = 0.1,
        max_backoff: float = 1.0,
        backoff_multiplier: float = 2.0,
        retryable_status_codes: Sequence[grpc.StatusCode] = _DEFAULT_RETRYABLE_CODES,
        require_operator_contract: bool = False,
        expected_product: str = PRODUCT,
        expected_operator_contract_version: str = OPERATOR_CONTRACT_VERSION,
    ) -> None:
        super().__init__(
            target,
            channel=channel,
            options=options,
            token=token,
            metadata=metadata,
            secure=secure,
            root_certificates=root_certificates,
            private_key=private_key,
            certificate_chain=certificate_chain,
            server_name_override=server_name_override,
            retry_attempts=retry_attempts,
            initial_backoff=initial_backoff,
            max_backoff=max_backoff,
            backoff_multiplier=backoff_multiplier,
            retryable_status_codes=retryable_status_codes,
            require_operator_contract=require_operator_contract,
            expected_product=expected_product,
            expected_operator_contract_version=expected_operator_contract_version,
        )
        self.stub = service_pb2_grpc.AgentServiceStub(self._channel)

    async def get_agent_status(self) -> service_pb2.GetAgentStatusResponse:
        return self._enforce_operator_contract(
            await self._invoke(
                self.stub.GetAgentStatus,
                service_pb2.GetAgentStatusRequest(),
            )
        )

    async def get_status_issue_catalog(self) -> service_pb2.GetStatusIssueCatalogResponse:
        return self._enforce_operator_contract(
            await self._invoke(
                self.stub.GetStatusIssueCatalog,
                service_pb2.GetStatusIssueCatalogRequest(),
            )
        )


class AsyncControlClient(_BaseAsyncOperatorClient):
    """Async gRPC client for ControlService."""

    def __init__(
        self,
        target: str,
        *,
        channel: grpc.aio.Channel | None = None,
        options: Sequence[tuple[str, Any]] = (),
        token: str | None = None,
        metadata: Mapping[str, Any] | Sequence[tuple[str, Any]] | None = None,
        secure: bool | None = None,
        root_certificates: bytes | None = None,
        private_key: bytes | None = None,
        certificate_chain: bytes | None = None,
        server_name_override: str | None = None,
        retry_attempts: int = 3,
        initial_backoff: float = 0.1,
        max_backoff: float = 1.0,
        backoff_multiplier: float = 2.0,
        retryable_status_codes: Sequence[grpc.StatusCode] = _DEFAULT_RETRYABLE_CODES,
        require_operator_contract: bool = False,
        expected_product: str = PRODUCT,
        expected_operator_contract_version: str = OPERATOR_CONTRACT_VERSION,
    ) -> None:
        super().__init__(
            target,
            channel=channel,
            options=options,
            token=token,
            metadata=metadata,
            secure=secure,
            root_certificates=root_certificates,
            private_key=private_key,
            certificate_chain=certificate_chain,
            server_name_override=server_name_override,
            retry_attempts=retry_attempts,
            initial_backoff=initial_backoff,
            max_backoff=max_backoff,
            backoff_multiplier=backoff_multiplier,
            retryable_status_codes=retryable_status_codes,
            require_operator_contract=require_operator_contract,
            expected_product=expected_product,
            expected_operator_contract_version=expected_operator_contract_version,
        )
        self.stub = service_pb2_grpc.ControlServiceStub(self._channel)

    async def get_control_status(self) -> service_pb2.GetControlStatusResponse:
        return self._enforce_operator_contract(
            await self._invoke(
                self.stub.GetControlStatus,
                service_pb2.GetControlStatusRequest(),
            )
        )

    async def get_status_issue_catalog(self) -> service_pb2.GetStatusIssueCatalogResponse:
        return self._enforce_operator_contract(
            await self._invoke(
                self.stub.GetStatusIssueCatalog,
                service_pb2.GetStatusIssueCatalogRequest(),
            )
        )
