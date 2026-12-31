// The typed labels of the architecture pictures. The drawing under them has no writing in it.
// Every measure is in pixels of the drawing (2752 x 1536); x and y are the label's top left corner.
#let ink = rgb("#111827")
#let green = rgb("#4f9d62"); #let violet = rgb("#8068bd"); #let blue = rgb("#3f86bb"); #let teal = rgb("#33898f")
#let orange = rgb("#c07a2c"); #let slate = rgb("#475569"); #let red = rgb("#c0504d"); #let gray = rgb("#94a3b8")
#let picture(base, body) = {
  set page(width: 2752pt, height: 1536pt, margin: 0pt)
  set text(font: ("Helvetica Neue", "Helvetica", "Arial"), weight: "bold", fill: ink, hyphenate: false)
  place(image(base, width: 2752pt, height: 1536pt))
  body
}
// The band across the top: the picture's name, and in a few words what to see in it.
#let title(name, sub) = place(dx: 48pt, dy: 40pt, box(width: 2656pt, height: 104pt, fill: rgb("#f8fafcee"), stroke: 2.4pt + gray, radius: 14pt, inset: (x: 34pt),
  align(left + horizon, { text(size: 44pt, name); h(28pt); text(size: 27pt, weight: "medium", fill: slate, sub) })))
// A district's name: white on the district's own colour.
#let district(x, y, w, colour, name) = place(dx: x * 1pt, dy: y * 1pt, box(width: w * 1pt, height: 64pt, fill: colour, radius: 10pt, align(center + horizon, text(size: 32pt, fill: white, name))))
// One thing in the drawing: its name, and under it one short fact.
#let label(x, y, w, colour, name, sub: none, h: auto) = place(dx: x * 1pt, dy: y * 1pt, box(width: w * 1pt, height: if h != auto { h * 1pt } else if sub == none { 60pt } else { 94pt }, fill: rgb("#fffffff2"), stroke: 2.4pt + colour, radius: 9pt, inset: (x: 8pt),
  align(center + horizon, { set par(leading: 7pt); text(size: 29pt, name); if sub != none { linebreak(); text(size: 22.5pt, weight: "medium", sub) } })))
// A part that is not built: the same label with a broken edge. Its words say "planned".
#let planned(x, y, w, name, sub: none) = place(dx: x * 1pt, dy: y * 1pt, box(width: w * 1pt, height: if sub == none { 60pt } else { 94pt }, fill: rgb("#f8fafcf2"), stroke: (paint: slate, thickness: 2.4pt, dash: "dashed"), radius: 9pt, inset: (x: 8pt),
  align(center + horizon, { set par(leading: 7pt); text(size: 29pt, fill: slate, name); if sub != none { linebreak(); text(size: 22.5pt, weight: "medium", fill: slate, sub) } })))
// The direction of a road: from one point to another, with a white edge so that it is seen on any colour.
#let arrow(x1, y1, x2, y2, colour: ink) = {
  let dx = x2 - x1; let dy = y2 - y1; let n = calc.sqrt(dx * dx + dy * dy); let ux = dx / n; let uy = dy / n
  let p(a, b) = (a * 1pt, b * 1pt); let bx = x2 - 30 * ux; let by = y2 - 30 * uy
  let head = (p(x2, y2), p(bx - 17 * uy, by + 17 * ux), p(bx + 17 * uy, by - 17 * ux))
  for (c, t) in ((white, 17pt), (colour, 9pt)) {
    place(line(start: p(x1, y1), end: p(bx, by), stroke: (paint: c, thickness: t, cap: "round")))
    place(polygon(fill: c, stroke: if c == white { 8pt + white } else { none }, ..head))
  }
}
// A thin line from a label to the thing it names, when they cannot stand side by side.
#let pointer(x1, y1, x2, y2, colour: slate) = { place(line(start: (x1 * 1pt, y1 * 1pt), end: (x2 * 1pt, y2 * 1pt), stroke: 2.4pt + colour)); place(dx: (x2 - 6) * 1pt, dy: (y2 - 6) * 1pt, circle(radius: 6pt, fill: colour)) }
