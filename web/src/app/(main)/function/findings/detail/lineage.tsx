"use client";

import * as React from "react";

import { ExplorationGraph } from "@/components/exploration-graph";
import { Button } from "@/components/ui/button";
import { api } from "@/lib/api";
import type { Edge, TaskNode } from "@/lib/types";

// FindingLineageView renders the exploration sub-graph from the task's initial
// node down to this finding's node — the same 攻击链路图 canvas as the task graph,
// scoped to just this finding's lineage.
export function FindingLineageView({ findingId }: { findingId: string }) {
  const [nodes, setNodes] = React.useState<TaskNode[]>([]);
  const [edges, setEdges] = React.useState<Edge[]>([]);
  const [loaded, setLoaded] = React.useState(false);
  const [error, setError] = React.useState("");

  const [reloadTick, setReloadTick] = React.useState(0);

  React.useEffect(() => {
    let alive = true;
    // 切换 findingId 时先清空旧链路:否则新请求返回前一直展示上一个漏洞的图,
    // 失败时(此前 catch 静默吞错)更是长期停留在旧数据。
    setNodes([]);
    setEdges([]);
    setLoaded(false);
    setError("");
    api
      .findingLineage(findingId)
      .then((g) => {
        if (!alive) return;
        // http() 在 204 时返回 undefined as T：直接读 g.nodes 会抛 TypeError，
        // 被下面的 catch 收成「加载链路失败」的同时把真实原因盖掉。这里判空即可。
        setNodes(g?.nodes ?? []);
        setEdges(g?.edges ?? []);
      })
      .catch((err: unknown) => {
        if (!alive) return;
        setError(err instanceof Error && err.message ? err.message : "加载链路失败");
      })
      .finally(() => {
        if (alive) setLoaded(true);
      });
    return () => {
      alive = false;
    };
  }, [findingId, reloadTick]);

  if (error) {
    return (
      <div className="flex flex-col items-center gap-3 p-6 text-center">
        <p className="text-destructive text-sm">加载链路失败：{error}</p>
        <Button variant="outline" size="sm" onClick={() => setReloadTick((n) => n + 1)}>
          重试
        </Button>
      </div>
    );
  }

  if (loaded && nodes.length === 0) {
    return (
      <p className="text-muted-foreground p-6 text-sm">
        无链路可展示（该漏洞未关联探索节点，或所属任务已删除）。
      </p>
    );
  }

  return (
    <ExplorationGraph
      nodes={nodes}
      edges={edges}
      className="h-[68vh]"
      emptyHint={loaded ? "无链路" : "加载中…"}
    />
  );
}
