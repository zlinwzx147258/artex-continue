import Link from "next/link";

import { siGithub } from "simple-icons";

import { SimpleIcon } from "@/components/simple-icon";
import { Card, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";

export function SidebarSupportCard() {
  return (
    <Card size="sm" className="overflow-hidden shadow-none group-data-[collapsible=icon]:hidden">
      <CardHeader className="min-w-0 px-4">
        <CardTitle className="truncate text-sm">ARTEX Continue</CardTitle>
        <CardDescription className="line-clamp-2">
          Feedback &amp; issues on&nbsp;
          <Link
            href="https://github.com/zlinwzx147258/artex-continue"
            target="_blank"
            rel="noreferrer"
            aria-label="Open ARTEX Continue on GitHub"
            className="inline-flex items-center text-foreground"
          >
            <SimpleIcon icon={siGithub} aria-hidden className="size-3 fill-current" />
          </Link>
          .
        </CardDescription>
      </CardHeader>
    </Card>
  );
}
