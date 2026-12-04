import type { ChangeFileDelta, Node } from "../api/types";

const cmpTreeNodes = (a: Node, b: Node): number => {
  if (!!a.dir !== !!b.dir) return a.dir ? -1 : 1;
  const an = a.name.toLowerCase();
  const bn = b.name.toLowerCase();
  if (an !== bn) return an < bn ? -1 : 1;
  return a.name < b.name ? -1 : a.name > b.name ? 1 : 0;
};

/** Apply a complete small SSE change frame without fetching /tree using O(depth) structural sharing. */
export function applyTreeDeltas(root: Node, deltas: ChangeFileDelta[]): Node {
  if (!deltas.length) return root;

  const cloned = new Set<Node>();
  const touchedDirs = new Set<Node>();
  let next: Node | null = null;

  const ensureClone = (orig: Node): Node => {
    if (cloned.has(orig)) return orig;
    const children = orig.children ? orig.children.slice() : undefined;
    let copy: Node;
    if (orig.dir) {
      const { time: _dropTime, ...rest } = orig;
      void _dropTime;
      copy = { ...rest, dir: true, children };
    } else {
      copy = { ...orig, children };
    }
    cloned.add(copy);
    return copy;
  };

  const ensureNext = (): Node => {
    if (!next) {
      next = ensureClone(root);
      if (!next.children) next.children = [];
    }
    return next;
  };

  for (const delta of deltas) {
    const parts = delta.path.split("/").filter(Boolean);
    if (!parts.length) continue;
    const leaf = parts[parts.length - 1];

    if (delta.op === "put") {
      let parent = ensureNext();
      for (let i = 0; i < parts.length - 1; i++) {
        const name = parts[i];
        const path = parts.slice(0, i + 1).join("/");
        const kids = parent.children || (parent.children = []);
        const idx = kids.findIndex((c) => c.name === name);
        let child: Node;
        if (idx < 0 || !kids[idx].dir) {
          child = { name, path, dir: true, children: [] };
          cloned.add(child);
          if (idx >= 0) kids[idx] = child;
          else kids.push(child);
          // Also drop any duplicate entries matching name if input wasn't deduplicated.
          for (let j = kids.length - 1; j >= 0; j--) {
            if (kids[j] !== child && kids[j].name === name) kids.splice(j, 1);
          }
          touchedDirs.add(parent);
        } else {
          child = ensureClone(kids[idx]);
          if (!child.children) child.children = [];
          if (kids[idx] !== child) kids[idx] = child;
        }
        parent = child;
      }
      const file: Node = {
        name: leaf,
        path: delta.path,
        size: delta.size,
        time: delta.time,
        user: delta.user,
        user_name: delta.user_name,
        author: delta.author,
        device: delta.device,
        link: delta.link,
      };
      const kids = parent.children || (parent.children = []);
      let replaced = false;
      for (let j = kids.length - 1; j >= 0; j--) {
        if (kids[j].name === leaf) {
          if (!replaced) {
            kids[j] = file;
            replaced = true;
          } else {
            kids.splice(j, 1);
          }
        }
      }
      if (!replaced) kids.push(file);
      touchedDirs.add(parent);
    } else if (delta.op === "delete") {
      const base = next ?? root;
      const chain: Array<{ dir: Node; childIdx: number }> = [];
      let cur: Node = base;
      let foundDirChain = true;
      for (let i = 0; i < parts.length - 1; i++) {
        const idx = cur.children?.findIndex((c) => c.name === parts[i] && c.dir) ?? -1;
        if (idx < 0) {
          foundDirChain = false;
          break;
        }
        chain.push({ dir: cur, childIdx: idx });
        cur = cur.children![idx];
      }
      if (!foundDirChain || !cur.children) continue;
      if (!cur.children.some((c) => c.name === leaf && !c.dir)) continue;

      // Leaf exists: clone along chain root -> cur and mutate only touched dirs.
      let parent = ensureNext();
      const clonedChain: Array<{ dir: Node; childIdx: number }> = [];
      for (const step of chain) {
        const kids = parent.children!;
        const child = ensureClone(kids[step.childIdx]);
        kids[step.childIdx] = child;
        clonedChain.push({ dir: parent, childIdx: step.childIdx });
        parent = child;
      }
      const leafKids = parent.children || (parent.children = []);
      for (let j = leafKids.length - 1; j >= 0; j--) {
        if (leafKids[j].name === leaf && !leafKids[j].dir) {
          leafKids.splice(j, 1);
        }
      }
      touchedDirs.add(parent);
      // Prune newly empty directories bottom-up (never prune root).
      let prunedChildEmpty = leafKids.length === 0;
      for (let i = clonedChain.length - 1; i >= 0 && prunedChildEmpty; i--) {
        const ancestor = clonedChain[i].dir;
        const pKids = ancestor.children!;
        pKids.splice(clonedChain[i].childIdx, 1);
        touchedDirs.add(ancestor);
        prunedChildEmpty = pKids.length === 0;
      }
    }
  }

  if (!next) return root;
  for (const dir of touchedDirs) {
    dir.children?.sort(cmpTreeNodes);
  }
  return next;
}
