"use client";

import * as React from "react";

import { Card, CardContent } from "@/components/ui/card";
import { ExplorationGraph } from "@/components/exploration-graph";
import { api } from "@/lib/api";
import type { Edge, TaskNode } from "@/lib/types";

export function GraphTab({ taskId }: { taskId: string }) {
  const [nodes, setNodes] = React.useState<TaskNode[]>([]);
  const [edges, setEdges] = React.useState<Edge[]>([]);
  // 上一次图数据的签名:轮询拿到相同数据时跳过 setState,避免整图无谓重建(拖动时
  // 才不会被 20s 轮询打断而顿挫)。只取影响渲染的字段。
  const sigRef = React.useRef("");

  React.useEffect(() => {
    let cancelled = false;
    sigRef.current = ""; // 换任务:强制下一次刷新
    // 同时清空旧图:否则新任务请求返回前会继续展示上一个任务的图谱,且新任务首次请求
    // 失败(catch 保持上次数据)时旧图会一直残留。
    setNodes([]);
    setEdges([]);
    const load = () => {
      api
        .explorationGraph(taskId)
        .then((g) => {
          if (cancelled) return;
          const ns = g.nodes ?? [];
          const es = g.edges ?? [];
          // 签名必须覆盖「真正被渲染」的字段：inherited 决定 isLive 边框与「继承，只读」
          // 徽标，source_task_id 是徽标文案，origin/ts 出现在详情面板里。漏掉这四个时，
          // 它们变化而 type/state/priority/payload 不变，签名判定「无变化」直接 return，
          // 图会静默停留在旧数据上。其他字段（如 delete_reason）未被渲染，不收。
          const sig = JSON.stringify([
            ns.map((n) => [
              n.id,
              n.type,
              n.state,
              n.priority,
              n.payload,
              n.inherited,
              n.source_task_id,
              n.origin,
              n.ts,
            ]),
            es.map((e) => [e.src, e.dst, e.rel]),
          ]);
          if (sig === sigRef.current) return; // 无变化 → 不重建
          sigRef.current = sig;
          setNodes(ns);
          setEdges(es);
        })
        .catch(() => {
          /* keep last good data */
        });
    };
    load();
    const timer = setInterval(load, 20000);
    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, [taskId]);

  return (
    <Card>
      <CardContent className="p-0">
        <ExplorationGraph nodes={nodes} edges={edges} className="h-[72vh]" />
      </CardContent>
    </Card>
  );
}
