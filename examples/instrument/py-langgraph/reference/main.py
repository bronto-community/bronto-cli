"""A tiny support agent (LangGraph), instrumented the Bronto way (see telemetry.py)."""
import logging
import os

from langchain.agents import create_agent
from langchain_core.tools import tool
from langchain_openai import ChatOpenAI

import telemetry

log = logging.getLogger("support-agent")

model = ChatOpenAI(
    model=os.getenv("MODEL", "gpt-5-mini"),
    base_url=os.getenv("OPENAI_BASE_URL", "https://api.openai.com/v1"),
    api_key=os.getenv("OPENAI_API_KEY", "mock-key"),
)


@tool
def lookup_order(order_id: str) -> str:
    """Look up the status of an order."""
    log.info("looking up order %s", order_id)
    return f"Order {order_id}: shipped yesterday, arrives in 2 days."


@tool
def refund_policy(topic: str) -> str:
    """Return the refund policy for a topic."""
    return "Refunds are accepted within 30 days of delivery."


agent = create_agent(model, tools=[lookup_order, refund_policy], system_prompt="You are a concise customer support agent.")


def main() -> None:
    shutdown = telemetry.setup()
    log.info("support conversation started")
    result = agent.invoke({"messages": [("user", "Where is my order A-1001, and can I get a refund?")]})
    log.info("support conversation finished")
    print(result["messages"][-1].content)
    shutdown()


if __name__ == "__main__":
    main()
