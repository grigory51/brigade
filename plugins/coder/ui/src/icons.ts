import { createElement, type IconNode } from "lucide";

export function icon(shape: IconNode, size = 16): SVGElement {
  return createElement(shape, {
    width: size, height: size, "stroke-width": 1.75, "aria-hidden": "true", class: "coder-icon",
  });
}
