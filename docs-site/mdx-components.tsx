import defaultMdxComponents from "fumadocs-ui/mdx";
import type { MDXComponents } from "mdx/types";
import { DocDiagram } from "@/components/doc-diagram";
import { DocShot } from "@/components/doc-shot";

// The docs page passes this mapping to every MDX body, so fenced code,
// headings, links, tables, diagrams and framed screenshots get consistent renderers.
// Callout/Tabs/Steps/Cards are still imported explicitly at the top of each .mdx.
export function getMDXComponents(components?: MDXComponents): MDXComponents {
  return { ...defaultMdxComponents, DocDiagram, DocShot, ...components };
}
