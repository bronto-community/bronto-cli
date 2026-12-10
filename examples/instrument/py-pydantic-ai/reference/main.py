"""A tiny support agent, instrumented the Bronto way (see telemetry.py)."""
import logging
import os

from pydantic_ai import Agent
from pydantic_ai.models.anthropic import AnthropicModel
from pydantic_ai.providers.anthropic import AnthropicProvider

import telemetry

log = logging.getLogger("support-agent")

model = AnthropicModel(
    os.getenv("MODEL", "claude-sonnet-5-5"),
    provider=AnthropicProvider(
        base_url=os.getenv("ANTHROPIC_BASE_URL", "https://api.anthropic.com"),
        api_key=os.getenv("ANTHROPIC_API_KEY", "mock-key"),
    ),
)

agent = Agent(model, instructions="You are a concise customer support agent.")


@agent.tool_plain
def lookup_order(order_id: str) -> str:
    """Look up the status of an order."""
    log.info("looking up order %s", order_id)
    return f"Order {order_id}: shipped yesterday, arrives in 2 days."


@agent.tool_plain
def refund_policy(topic: str) -> str:
    """Return the refund policy for a topic."""
    return "Refunds are accepted within 30 days of delivery."


def main() -> None:
    shutdown = telemetry.setup()
    log.info("support conversation started")
    result = agent.run_sync("Where is my order A-1001, and can I get a refund?")
    log.info("support conversation finished")
    print(result.output)
    shutdown()


if __name__ == "__main__":
    main()
