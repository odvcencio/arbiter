import os

import grpc

from arbiter_sdk import ArbiterClient

SOURCE = """
rule Approve {
    when { user.score >= 700 }
    then Approved { tier: "gold" }
}
"""


def main() -> None:
    port = os.environ.get("ARBITER_SDK_SMOKE_PORT", "18081")
    with ArbiterClient(f"http://127.0.0.1:{port}") as client:
        publish = client.publish_bundle("python-smoke", SOURCE)
        result = client.evaluate_rules(
            bundle_name="python-smoke",
            context={"user": {"score": 720}},
            request_id="py-smoke",
        )
        if len(result.matched) != 1 or result.matched[0].action != "Approved":
            raise SystemExit(f"unexpected evaluate response: {result}")
        bundle = client.get_bundle(bundle_id=publish.bundle_id)
        assert bundle.rules_artifact and len(bundle.bundle.rules_artifact_sha256) == 64

        class LostReply(grpc.RpcError):
            def code(self):
                return grpc.StatusCode.UNAVAILABLE

        rollback_calls = 0

        def rollback(_request, *, metadata=None):
            nonlocal rollback_calls
            rollback_calls += 1
            raise LostReply()

        client.stub.RollbackBundle = rollback
        try:
            client.rollback_bundle("python-smoke")
        except LostReply:
            assert rollback_calls == 1
        else:
            raise AssertionError("rollback should propagate the transport error")
        print(f"python sdk ok: {publish.bundle_id}")


if __name__ == "__main__":
    main()
