# SmallCloud — Infrastructure Visualization

**Classification:** Concept exploration (multi-node), Approved design (node cards)

## v1 truth
Single-node is the production reality; multi-node rendering is concept-only and labeled as such.

## Node card
Name (`edge-<region>-<n>`) · status badge · CPU/MEM meter bars · heartbeat age · runtime version · app count. Degraded/offline states degrade the whole card, not just the badge.

## Topology concept
Nodes → apps → releases → routes drawn as a containment tree, not a traffic-flow graph (SmallCloud is honest about what it measures — no fake packet viz).

## Budget overlay
Infrastructure views carry the same budget bars — spend is as first-class as CPU.

## Anti-patterns avoided
No animated globe, no fake edge-network map, no metrics we can't source from the daemon.
