"""LangGraph with its Postgres checkpointer, as its documentation sets it up:
a StateGraph over MessagesState, ToolNode, and AsyncPostgresSaver on a psycopg
pool (pool size left at its default). The variant is the durability mode:
"async" is the default of invoke(), "sync" the strongest."""
from __future__ import annotations

import os

from .base import Setup


async def build_graph(dsn: str):
    from langchain_anthropic import ChatAnthropic
    from langchain_core.messages import SystemMessage
    from langchain_core.tools import tool
    from langgraph.checkpoint.postgres.aio import AsyncPostgresSaver
    from langgraph.graph import START, MessagesState, StateGraph
    from langgraph.prebuilt import ToolNode, tools_condition
    from psycopg.rows import dict_row
    from psycopg_pool import AsyncConnectionPool

    from tools import FUNCTIONS, MAX_TOKENS, MODEL, SYSTEM

    pool = AsyncConnectionPool(dsn, open=False,
                               kwargs={"autocommit": True, "prepare_threshold": 0, "row_factory": dict_row})
    await pool.open()
    saver = AsyncPostgresSaver(pool)
    await saver.setup()

    tools = [tool(f) for f in FUNCTIONS.values()]
    model = ChatAnthropic(model=MODEL, max_tokens=MAX_TOKENS).bind_tools(tools, cache_control={"type": "ephemeral"})
    system = SystemMessage(content=[{"type": "text", "text": SYSTEM, "cache_control": {"type": "ephemeral"}}])

    async def agent(state: MessagesState):
        return {"messages": [await model.ainvoke([system, *state["messages"]])]}

    g = StateGraph(MessagesState)
    g.add_node("agent", agent)
    g.add_node("tools", ToolNode(tools))
    g.add_edge(START, "agent")
    g.add_conditional_edges("agent", tools_condition)
    g.add_edge("tools", "agent")
    return g.compile(checkpointer=saver)


async def client(variant: str):
    graph = await build_graph(os.environ["BENCH_DSN"])

    async def run_one(job):
        # resume (crash.py): continue the thread from its last checkpoint.
        await graph.ainvoke(None if job.get("resume") else {"messages": [("user", job["message"])]},
                            {"configurable": {"thread_id": job["id"]}, "recursion_limit": 100_000},
                            durability=variant)

    return run_one


class LangGraph(Setup):
    def __init__(self, ctx, durability: str):
        super().__init__(ctx)
        self.durability, self.name = durability, "langgraph-" + durability

    def start(self, env):
        self.start_runner("langgraph_pg:" + self.durability, env)

    def data_tables(self):
        return ["checkpoints", "checkpoint_blobs", "checkpoint_writes"]
