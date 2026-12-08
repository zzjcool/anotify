/**
 * FlowGraph —— 工作流图渲染器（HTML 节点 + SVG 连线 + dagre 布局）
 *
 * 为什么自己渲染节点而不用图库：
 *   图库（Cytoscape / G6 / vis）的节点本质是"一个背景色 + 一条边框 + 一段
 *   文本"。做不出卡片节点（图标 + 标题 + 副标题 + 状态徽章 + 悬浮操作），
 *   也做不出"每个能力自定义外观"这种需求。要做成卡片就必须用真正的 DOM。
 *
 * 分工：
 *   dagre  → 只算坐标（分层、排序、减少交叉）
 *   HTML   → 画节点（任意结构、任意样式、可换肤）
 *   SVG    → 画连线（贝塞尔 + 箭头）
 *
 * 用法：
 *   const g = FlowGraph.mount(el, {
 *     nodes: [{ id, label, sub, kind, root, icon, accent, badge }],
 *     edges: [{ from, to, port, cycle, muted }],
 *     onNodeClick: (node) => {},
 *   });
 *   g.fit();      // 缩放至全景
 *   g.destroy();  // 清理（含 window 监听）
 *
 * 自定义节点外观：
 *   默认按 kind 上色（见 ui.css 的 .wf-node.is-*）。要覆盖单个节点，
 *   在 node 上给 { accent: "#f00", icon: "🔥" } 即可 —— 这些会变成内联
 *   样式，优先级高于 kind 类。
 *
 * 依赖：vendor/dagre.min.js（全局 dagre）
 */
(function () {
	"use strict";

	// SVG 命名空间：createElementNS 才是创建 SVG 元素的正确方式，
	// createElement("path") 会得到一个 HTMLUnknownElement，什么也不画。
	/**
	 * replaySteps —— 回放一共几步 = 执行拍 + 触发器那一拍。
	 *
	 * playEnter 的时间表里「第 0 拍：触发器」本来就是一步（`push(0, () => lightNode(ROOT_ID))`），
	 * 所以「源 → 能力」这种单任务链路是**两步**：可播、也该出现重播/速度按钮。
	 * 之前两处判据都只数 beats（`beats.length >= 2`），单任务 trace 连按钮都没有 ——
	 * 而图上明明画着源和它的一次执行，用户看到的是"播放按钮没了"。
	 *
	 * 触发器只在**真的画在图上**时才算（nodes 里存在这个 id）：首页那种只有执行链、
	 * 没有底图的图里 root 是空串或不存在，不能凭空多出一拍。
	 */
	function replaySteps(beats, rootId, nodes) {
		const hasTrigger = !!(rootId && (nodes || []).some((n) => n && n.id === rootId));
		return (beats || []).length + (hasTrigger ? 1 : 0);
	}

	const SVG_NS = "http://www.w3.org/2000/svg";

	function svg(tag, attrs) {
		const n = document.createElementNS(SVG_NS, tag);
		if (attrs) for (const k in attrs) n.setAttribute(k, attrs[k]);
		return n;
	}

	/**
	 * nodeTitle —— 节点标题：**数据**（能力显示名 / 源名 / 任务 id），不是界面文案。
	 *
	 * 内容是资源里的原样文字，所以要标 `data-raw-content`。i18n 的残留扫描只放行
	 * 「纯文本 SPAN」，拿不到这个标记时会把 mock 里的中文显示名判成 en/es 页的
	 * 中文泄漏（真实红过：首页/链路页/源页的图）。
	 * 结构不变：类仍挂在外层 div 上（样式按外层选），里面只有一个文本 span。
	 */
	function nodeTitle(cls, text) {
		const box = div(cls);
		const label = document.createElement("span");
		label.setAttribute("data-raw-content", "");
		label.textContent = String(text == null ? "" : text);
		box.appendChild(label);
		return box;
	}

	function div(cls, text) {
		const n = document.createElement("div");
		if (cls) n.className = cls;
		if (text != null) n.textContent = String(text);
		return n;
	}

	/**
	 * 控件图标（24×24 线性图标，stroke=currentColor）。
	 *
	 * 为什么不用 Unicode 字符：⛶ / ⤢ 这类符号在字体缺字时会被渲染成「豆腐块」
	 * （DejaVu / 部分 Linux Chrome 就没有 ⤢），一个方块按钮看起来像坏了。
	 * 内联 SVG 不依赖字体，永远画得出来。
	 */
	function ctrlIcon(name) {
		const paths = {
			"zoom-in": ["M12 5v14", "M5 12h14"],
			"zoom-out": ["M5 12h14"],
			// 原本和 expand（四角向外）只差箭头方向，在 14px 图标尺寸下
			// 几乎看不出区别，用户会以为是重复按钮。现在改成"中间一个框 +
			// 四角折角"，轮廓差异明显。
			fit: [
				"M8 8h8v8H8z",
				"M4 8V4h4",
				"M16 4h4v4",
				"M4 16v4h4",
				"M20 16v4h-4",
			],
			replay: ["M3 12a9 9 0 1 0 9-9 9.75 9.75 0 0 0-6.74 2.74L3 8", "M3 3v5h5"],
			expand: ["M4 9V4h5", "M20 9V4h-5", "M4 15v5h5", "M20 15v5h-5"],
			collapse: ["M9 4v5H4", "M15 4v5h5", "M9 20v-5H4", "M15 20v-5h5"],
		};
		const ns = "http://www.w3.org/2000/svg";
		const el = document.createElementNS(ns, "svg");
		el.setAttribute("viewBox", "0 0 24 24");
		el.setAttribute("fill", "none");
		el.setAttribute("stroke", "currentColor");
		el.setAttribute("stroke-width", "1.7");
		el.setAttribute("stroke-linecap", "round");
		el.setAttribute("stroke-linejoin", "round");
		el.setAttribute("aria-hidden", "true");
		el.classList.add("flograph-ctrl-icon");
		for (const d of paths[name] || []) {
			const p = document.createElementNS(ns, "path");
			p.setAttribute("d", d);
			el.appendChild(p);
		}
		return el;
	}

	/**
	 * 连线路径：从 (x1,y1) 到 (x2,y2) 的三次贝塞尔。
	 *
	 * 控制点用垂直偏移（TB 布局下边从底部出、顶部进），这样曲线是
	 * "先往下走再拐过去"，跟 n8n / 流程图工具的观感一致。
	 * 偏移量取两点垂直距离的一半（有上下限），距离近时不要画成直线。
	 */
	function edgePath(x1, y1, x2, y2, horizontal) {
		if (horizontal) {
			const dx = Math.max(Math.abs(x2 - x1) * 0.5, 20);
			return `M ${x1} ${y1} C ${x1 + dx} ${y1}, ${x2 - dx} ${y2}, ${x2} ${y2}`;
		}
		const dy = Math.max(Math.abs(y2 - y1) * 0.5, 18);
		return `M ${x1} ${y1} C ${x1} ${y1 + dy}, ${x2} ${y2 - dy}, ${x2} ${y2}`;
	}

	/**
	 * pickLabelSpot 给边标签找一个不压节点、不压别的标签的落点。
	 *
	 * 标签是绝对定位的 DOM，和 SVG 路径不在一个坐标系（zoom/pan 只作用于
	 * 共同的 viewport），所以必须自己算避让 —— 之前固定放 42% 处，
	 * 那个点可能正好落在某个节点矩形里，看上去就是"文字乱标"。
	 *
	 * 候选顺序从路径中点向两边扩散（0.5 → 0.42/0.58 → 0.34/0.66 …），
	 * 取第一个既不撞节点也不撞已放标签的。全撞就退回中点：
	 * 挤一点也比丢失"这条路走过几次"要好。
	 */
	function pickLabelSpot(points, x1, y1, x2, y2, el, nodeBoxes, labelBoxes) {
		const w = el.offsetWidth || 40;
		const h = el.offsetHeight || 16;

		const hitsNode = (cx, cy) => {
			const l = cx - w / 2;
			const r = cx + w / 2;
			const t = cy - h / 2;
			const b = cy + h / 2;
			for (const n of nodeBoxes) {
				if (l < n.right + 3 && r > n.left - 3 && t < n.bottom + 3 && b > n.top - 3) {
					return true;
				}
			}
			return false;
		};
		const hitsLabel = (cx, cy) => {
			const l = cx - w / 2;
			const r = cx + w / 2;
			const t = cy - h / 2;
			const b = cy + h / 2;
			for (const o of labelBoxes) {
				if (l < o.right + 2 && r > o.left - 2 && t < o.bottom + 2 && b > o.top - 2) {
					return true;
				}
			}
			return false;
		};

		const cands = [0.5];
		for (let k = 1; k <= 5; k++) {
			cands.push(0.5 - k * 0.08, 0.5 + k * 0.08);
		}

		for (const t of cands) {
			if (t <= 0.06 || t >= 0.94) continue;
			const [cx, cy] = pointAlongPath(points, x1, y1, x2, y2, t);
			if (!hitsNode(cx, cy) && !hitsLabel(cx, cy)) {
				return { x: cx, y: cy, w, h };
			}
		}
		const [mx, my] = pointAlongPath(points, x1, y1, x2, y2, 0.5);
		return { x: mx, y: my, w, h };
	}

	/**
	 * snapEnd 把路径末端吸附到目标节点边界外 gap 像素处。
	 *
	 * 要同时满足两件事：
	 *   1. **贴住节点** —— 离远了看上去就是"线断了"
	 *   2. **别压进节点** —— 节点画在 SVG 上层，箭头有一像素落进节点矩形
	 *      就被盖住，看上去像"箭头缺了一半"
	 *
	 * 做法：找"最后一个还在【外扩 gap 后的框】外面"的折线顶点，从它朝
	 * 节点中心打射线，取与这个外扩框的**第一个**交点。
	 *
	 * 两个坑都踩过：
	 *
	 * ① 不能拿"折线与框的交点"当端点：dagre 的折线末点本身就在节点边界
	 *    上（它会补一个 node-intersect 点），据此求交会偏出去 17~27px，
	 *    渲染出来就是箭头悬空、看起来没连上。
	 *
	 * ② 反向搜索必须用**外扩后的框**，不能用原节点框。因为边界上的点
	 *    不算"在节点内部"，会被当成合格的起点；从边界朝中心打射线就会
	 *    **穿过整个节点**、从对面穿出去 —— 实测虚线直穿
	 *    「生成变更日志」，箭头落在节点下方的外面。
	 */
	function snapEnd(points, x1, y1, x2, y2, box, gap) {
		const full = [{ x: x1, y: y1 }].concat(points || [], [{ x: x2, y: y2 }]);
		if (!box) return { pts: points || [], x: x2, y: y2 };

		const l = box.x - box.width / 2 - gap;
		const r = box.x + box.width / 2 + gap;
		const t = box.y - box.height / 2 - gap;
		const b = box.y + box.height / 2 + gap;
		const outside = (q) => q.x <= l || q.x >= r || q.y <= t || q.y >= b;

		let j = -1;
		for (let k = full.length - 1; k >= 0; k--) {
			if (outside(full[k])) {
				j = k;
				break;
			}
		}

		// 必须用 slab 法：四条边分别求交会落在延长线上（实测交点 x=361.6 在框外 25px）。
		const firstHit = (from) => {
			let dx = box.x - from.x;
			let dy = box.y - from.y;
			const len = Math.hypot(dx, dy);
			if (!len) return null;
			dx /= len;
			dy /= len;

			let tmin = -Infinity;
			let tmax = Infinity;

			if (dx === 0) {
				if (from.x < l || from.x > r) return null;
			} else {
				let t1 = (l - from.x) / dx;
				let t2 = (r - from.x) / dx;
				if (t1 > t2) {
					const tmp = t1;
					t1 = t2;
					t2 = tmp;
				}
				tmin = Math.max(tmin, t1);
				tmax = Math.min(tmax, t2);
			}

			if (dy === 0) {
				if (from.y < t || from.y > b) return null;
			} else {
				let t1 = (t - from.y) / dy;
				let t2 = (b - from.y) / dy;
				if (t1 > t2) {
					const tmp = t1;
					t1 = t2;
					t2 = tmp;
				}
				tmin = Math.max(tmin, t1);
				tmax = Math.min(tmax, t2);
			}

			if (tmax < tmin) return null;
			const enter = tmin > 0 ? tmin : 0;
			if (enter > len) return null;
			return { x: from.x + dx * enter, y: from.y + dy * enter };
		};

		if (j >= 0) {
			const tip = firstHit(full[j]);
			if (tip) return { pts: full.slice(1, j + 1), x: tip.x, y: tip.y };
		}


		const near = firstHit(full[0]);
		if (near) return { pts: [], x: near.x, y: near.y };
		return { pts: [], x: box.x, y: t };
	}

		/**
	 * pointAlongPath 取"实际画出来的那条折线"上 42% 位置的点。
	 *
	 * 用来放边标签。必须和 pathFromPoints 用**同一组点**，
	 * 否则标签会飘到没有线经过的地方。
	 */
	function pointAlongPath(points, x1, y1, x2, y2, t) {
		const pts = [{ x: x1, y: y1 }].concat(points || [], [{ x: x2, y: y2 }]);
		if (pts.length < 2) return [x1, y1];

		const segs = [];
		let total = 0;
		for (let i = 1; i < pts.length; i++) {
			const len = Math.hypot(pts[i].x - pts[i - 1].x, pts[i].y - pts[i - 1].y);
			segs.push(len);
			total += len;
		}
		if (total === 0) return [x1, y1];

		const want = total * t;
		let acc = 0;
		for (let i = 0; i < segs.length; i++) {
			if (acc + segs[i] >= want) {
				const k = segs[i] === 0 ? 0 : (want - acc) / segs[i];
				return [
					pts[i].x + (pts[i + 1].x - pts[i].x) * k,
					pts[i].y + (pts[i + 1].y - pts[i].y) * k,
				];
			}
			acc += segs[i];
		}
		return [x2, y2];
	}

	/**
	 * pathFromPoints 用 dagre 算出的绕行点画边。
	 *
	 * 为什么不直接用 `edgePath(x1,y1,x2,y2)` 两点贝塞尔：
	 *
	 *   dagre 的 `points` 里包含**绕开其它节点的折点**。忽略它、自己从
	 *   起点拉一条贝塞尔到终点，当两个节点横向错开时曲线会从中间
	 *   **穿过去**，正好压在节点本体上 —— 图上就是一团线糊在一起，
	 *   边标签也会落在别的节点上（截图里 passed / fixed 叠在
	 *   "应用修复" 卡片上就是这个原因）。
	 *
	 * 折线用二次贝塞尔把拐角磨圆一点，观感接近手绘流程图，
	 * 同时严格贴着 dagre 给的通道走，不穿节点。
	 */
	function pathFromPoints(points, x1, y1, x2, y2) {
		const pts = [{ x: x1, y: y1 }].concat(points || [], [{ x: x2, y: y2 }]);
		if (pts.length < 2) return "";

		const clean = [pts[0]];
		for (let i = 1; i < pts.length; i++) {
			const a = clean[clean.length - 1];
			if (Math.abs(a.x - pts[i].x) > 0.5 || Math.abs(a.y - pts[i].y) > 0.5) {
				clean.push(pts[i]);
			}
		}
		if (clean.length < 2) return `M ${x1} ${y1} L ${x2} ${y2}`;

		let d = `M ${clean[0].x} ${clean[0].y}`;
		for (let i = 1; i < clean.length; i++) {
			const prev = clean[i - 1];
			const cur = clean[i];
			if (i === clean.length - 1) {
				d += ` L ${cur.x} ${cur.y}`;
				break;
			}
			const next = clean[i + 1];
			const r = Math.min(
				8,
				Math.hypot(cur.x - prev.x, cur.y - prev.y) / 2,
				Math.hypot(next.x - cur.x, next.y - cur.y) / 2,
			);
			const p0 = {
				x: cur.x + ((prev.x - cur.x) / (Math.hypot(prev.x - cur.x, prev.y - cur.y) || 1)) * r,
				y: cur.y + ((prev.y - cur.y) / (Math.hypot(prev.x - cur.x, prev.y - cur.y) || 1)) * r,
			};
			const p1 = {
				x: cur.x + ((next.x - cur.x) / (Math.hypot(next.x - cur.x, next.y - cur.y) || 1)) * r,
				y: cur.y + ((next.y - cur.y) / (Math.hypot(next.x - cur.x, next.y - cur.y) || 1)) * r,
			};
			d += ` L ${p0.x} ${p0.y} Q ${cur.x} ${cur.y} ${p1.x} ${p1.y}`;
		}
		return d;
	}

	/**
	 * 边的修饰类。cycle（环路）优先于 muted（弱化/虚线）。
	 *
	 * 抽成函数是因为原来用了嵌套三元（e.cycle ? ... : e.muted ? ... : ""），
	 * 三处调用各写一遍既重复又难读。
	 *
	 * @param {boolean} withSpace 拼进已有 class 字符串时要带前导空格
	 */
	function edgeClass(e, withSpace) {
		let cls = "";
		if (e.muted) {
			cls = "is-muted";
		} else {
			// times 要如实反映"走了几次"，不能为了上色掺水。
			const n = Math.max(e.heat || 0, e.times || 0, e.cycle ? 2 : 0);
			if (n > 2) cls = "is-hot2";
			else if (n > 1) cls = "is-hot";
		}
		if (cls && withSpace) return " " + cls;
		return cls;
	}


	/**
	 * 边端点与节点边框之间留的空隙（像素）。
	 *
	 * 太小：箭头压进节点里被盖住；太大：看上去线没连上。
	 * 4px 是实测下来"箭头完整可见 + 明显贴着节点"的平衡点。
	 */
	const EDGE_GAP = 4;

	function rovingFocus(container, items) {
		if (!container || !items || !items.length) return;
		let active = 0;
		const setActive = (at) => {
			active = (at + items.length) % items.length;
			for (let i = 0; i < items.length; i++) items[i].tabIndex = i === active ? 0 : -1;
		};
		const move = (at) => {
			setActive(at);
			const el = items[active];
			if (el && typeof el.focus === "function") el.focus();
		};
		setActive(0);
		for (let i = 0; i < items.length; i++)
			items[i].addEventListener("focus", () => setActive(i));
		container.addEventListener("keydown", (ev) => {
			const at = items.indexOf(ev.target);
			if (at < 0) return;
			const key = ev.key;
			let next = at;
			if (key === "ArrowRight" || key === "ArrowDown" || key === "l" || key === "j") next = at + 1;
			else if (key === "ArrowLeft" || key === "ArrowUp" || key === "h" || key === "k") next = at - 1;
			else if (key === "Home") next = 0;
			else if (key === "End") next = items.length - 1;
			else return;
			ev.preventDefault();
			ev.stopPropagation();
			move(next);
		});
	}

	function wireNodeLink(el, node, onActivate, blocked) {
		el.setAttribute("role", "link");
		el.setAttribute("aria-label", String(node.label || node.id));
		el.addEventListener("keydown", (ev) => {
			if (ev.target !== el) return;
			if (ev.key !== "Enter" && ev.key !== " " && ev.key !== "Spacebar") return;
			ev.preventDefault();
			if (typeof blocked === "function" && blocked()) return;
			ev.stopPropagation();
			onActivate(ev);
		});
	}

	function mount(container, opts) {
		const options = opts || {};
		if (options.silk) return mountSilk(container, options);
		const nodes = (options.nodes || []).map((n) => Object.assign({}, n));
		const edges = (options.edges || []).map((e) => Object.assign({}, e));

		// sitegen 注入成 window.AnotifyI18n[lang].键 的平铺字典，调用方也可能
		// 通过 options.t 传入同一个字典的闭包。两条都支持，都拿不到用中文默认值。
		const tt = (k, d) => {
			if (typeof options.t === "function") {
				const v = options.t(k, d);
				if (v && v !== k) return v;
			}
			const dict = window.AnotifyI18n;
			if (dict && dict[k]) return dict[k];
			return d || k;
		};

		container.replaceChildren();
		container.classList.add("flograph");

		const viewport = div("flograph-viewport");
		const svgRoot = svg("svg", { class: "flograph-svg" });

		const defs = svg("defs");
		for (const [id, color] of [
			["arrow", "currentColor"],
			// 走过多次的边：同色系更深，表达"这条路走了很多次"
			["arrow-hot", "#6366f1"],
			["arrow-hot2", "#818cf8"],
		]) {
			const marker = svg("marker", {
				id: "fg-" + id,
				viewBox: "0 0 8 8",
				refX: "7",
				refY: "4",
				markerWidth: "6",
				markerHeight: "6",
				orient: "auto-start-reverse",
			});
			marker.appendChild(svg("path", { d: "M 0 0 L 8 4 L 0 8 z", fill: color }));
			defs.appendChild(marker);
		}
		svgRoot.appendChild(defs);

		viewport.appendChild(svgRoot);
		container.appendChild(viewport);

		// ---------- 1. 先建 DOM 节点并测量 ----------
		// dagre 需要每个节点的宽高才能布局。CSS 里宽度是 min/max 区间、
		// 高度随内容变化，所以必须先挂到 DOM 实测，不能瞎猜。
		// 先放到 viewport 里（还没定位），量完再排。
		const nodeEls = new Map();
		const clickable = [];
		for (const n of nodes) {
			const el = div("wf-node");
			el.dataset.nodeId = n.id;

			// kind 类：决定默认配色（执行状态：成功/失败/剪枝…）
			el.classList.add("is-" + (n.kind || "pipe"));
			// role 类：决定**结构身份**（origin / pipe / end）。
			// 和 kind 分开是刻意的：一个是"它在链上是什么"，一个是
			// "这次跑得怎么样"。同一个 pipe 可能成功也可能失败，
			// 而同一次 trace 里 origin/pipe/end 三种形状都该看得见。
			if (n.role) el.classList.add("role-" + n.role);
			// 源直接指向的（触发器产出）：左端锚点，加个标记
			if (n.entry) el.classList.add("is-entry");
			if (n.root) el.classList.add("is-root");
			if (n.cycle) el.classList.add("is-cycle");
			if (n.seen) el.classList.add("is-seen");

			// 单个节点的自定义外观（覆盖 kind 默认色）
			if (n.accent) {
				el.style.borderColor = n.accent;
			}

			const icon = div("wf-node-icon", n.icon || "◆");
			if (n.accent) {
				icon.style.background = hexA(n.accent, 0.16);
				icon.style.color = n.accent;
			}
			el.appendChild(icon);

			const body = div("wf-node-body");
			body.appendChild(nodeTitle("wf-node-title", n.label || n.id));
			if (n.sub) body.appendChild(div("wf-node-sub", n.sub));
			el.appendChild(body);

			if (n.badge) {
				if (typeof n.badge === "string") {
					const b = div("wf-node-dot");
					b.style.background = n.badge;
					el.appendChild(b);
				} else {
					el.appendChild(n.badge);
				}
			}

			if (options.onNodeClick) {
				el.style.cursor = "pointer";
				wireNodeLink(el, n, (ev) => options.onNodeClick(n, ev), () => moved);
				el.addEventListener("click", (ev) => {
					// 拖拽平移时不要误触发点击
					if (moved) return;
					ev.stopPropagation();
					options.onNodeClick(n, ev);
				});
				clickable.push(el);
			}
			if (options.renderNode) options.renderNode(el, n);

			viewport.appendChild(el);
			nodeEls.set(n.id, el);
		}
		rovingFocus(viewport, clickable);

		// 测量节点尺寸给 dagre 用。
		// **必须用 offsetWidth/offsetHeight，不能用 getBoundingClientRect()**：
		// 节点在一个被 transform:scale() 的 viewport 里，rect 拿到的是**缩放后**
		// 的尺寸。首次 fit 前 scale=1 时两者相同，但 ResizeObserver 触发
		// fit() 把 scale 提到 1.15 之后，rect 就变成 0.87 倍——用那个值重算
		// 布局会让 dagre 以为节点更窄，于是节点重叠。
		// offsetWidth 是布局尺寸，不受 transform 影响。
		// 另：节点是 position:absolute，先给临时定位让它在确定的上下文里测量。
		for (const n of nodes) {
			const el = nodeEls.get(n.id);
			el.style.left = "0px";
			el.style.top = "0px";
		}
		void viewport.offsetHeight; // 强制回流，确保样式应用完

		for (const n of nodes) {
			const el = nodeEls.get(n.id);
			n._w = el.offsetWidth;
			n._h = el.offsetHeight;
		}

		// ---------- 2. dagre 布局 ----------
		const g = new dagre.graphlib.Graph({ multigraph: true });
		g.setGraph({
			rankdir: options.rankdir || "TB",
			// 间距给足：卡片节点比图库的方块大得多，挤在一起连线会糊成一团
			nodesep: options.nodeSep != null ? options.nodeSep : 64,
			ranksep: options.rankSep != null ? options.rankSep : 78,
			marginx: 20,
			marginy: 20,
		});
		g.setDefaultEdgeLabel(() => ({}));

		for (const n of nodes) {
			g.setNode(n.id, { width: n._w, height: n._h });
		}
		// multigraph 要 edge name：同一对节点之间可能有多条边（不同出口）
		edges.forEach((e, i) => {
			if (g.hasNode(e.from) && g.hasNode(e.to)) {
				g.setEdge(e.from, e.to, {}, "e" + i);
			}
		});

		dagre.layout(g);

		// ---------- 3. 定位节点 ----------
		for (const n of nodes) {
			const p = g.node(n.id);
			if (!p) continue;
			const el = nodeEls.get(n.id);
			// dagre 给的是中心点，CSS 定位要给左上角
			el.style.left = p.x - n._w / 2 + "px";
			el.style.top = p.y - n._h / 2 + "px";
		}

		// ---------- 4. 画连线 ----------
		const horizontal = (options.rankdir || "TB") === "LR";
		// 入场动画要点亮的边元素（path 与它的边标签一起亮）
		const edgeEls = [];
		const labelEls = [];
		// 标签避让用的包围盒。
		// nodeBoxes 用 dagre 的坐标（和路径同一套坐标系）——不能拿
		// getBoundingClientRect，那会带上 zoom/pan 的变换，和路径对不上。
		const nodeBoxes = [];
		for (const n of nodes) {
			const p = g.node(n.id);
			if (!p) continue;
			nodeBoxes.push({
				left: p.x - p.width / 2,
				right: p.x + p.width / 2,
				top: p.y - p.height / 2,
				bottom: p.y + p.height / 2,
			});
		}
		const labelBoxes = [];
		// 必须在边循环之前算好 —— dagre 给的坐标这时已经定下来了。
		const gi = g.graph();
		const graphCenter = {
			x: (gi.width || 0) / 2,
			y: (gi.height || 0) / 2,
		};

		const edgePos = new Map();
		edges.forEach((e, i) => {
			const src = g.node(e.from);
			const dst = g.node(e.to);
			if (!src || !dst) return;

			// 出/进点按布局方向取边中点
			const x1 = horizontal ? src.x + src.width / 2 : src.x;
			const y1 = horizontal ? src.y : src.y + src.height / 2;
			const x2 = horizontal ? dst.x - dst.width / 2 : dst.x;
			const y2 = horizontal ? dst.y : dst.y - dst.height / 2;

			const le = g.edge(e.from, e.to, "e" + i);
			const pts = (le && le.points) || [];

			// 回边（环上的边）：画成绕到外侧的弧。
			// dagre 给回边的路点几乎就是两节点之间的一小段（它只是把边反向
			// 了一下），画出来看不出"这里是绕回来的"。而环是工作流的正常
			// 形状（失败 → 修 → 再测），必须让人一眼看见它闭合。
			// 为什么不"把 dagre 的点整体往外推"：那样末段切线会变成斜的，
			// 箭头侧着扎进节点，看起来又像反了。这里改成**显式构造**：
			// 从源节点朝向外的那个面出发，绕出去，再从目标节点同一个面
			// 垂直插回去 —— 末段一定垂直于节点边，箭头方向天然正确。
			let tip;
			if (e.loopback) {
				// 往外鼓的方向（背离画布中心），避免回边都往同一边挤
				const awayV = {
					x: src.x <= graphCenter.x ? -1 : 1,
					y: src.y <= graphCenter.y ? -1 : 1,
				};
				let sax;
				let say;
				let tax;
				let tay;
				let out;
				if (horizontal) {
					const sy = awayV.y;
					sax = src.x;
					say = src.y + (sy * src.height) / 2;
					tax = dst.x;
					tay = dst.y + (sy * dst.height) / 2;
					out = { x: 0, y: sy };
				} else {
					const sx2 = awayV.x;
					sax = src.x + (sx2 * src.width) / 2;
					say = src.y;
					tax = dst.x + (sx2 * dst.width) / 2;
					tay = dst.y;
					out = { x: sx2, y: 0 };
				}

				// 端点各让开 EDGE_GAP：正好落在边界线上的话箭头会压着边框
				const p0 = { x: sax + out.x * EDGE_GAP, y: say + out.y * EDGE_GAP };
				const p2 = { x: tax + out.x * EDGE_GAP, y: tay + out.y * EDGE_GAP };

				// 二次贝塞尔的控制点：中点再往外推 bulge。
				// 直接只放 2 个折点会画成一个尖三角（实测过），
				// 采样成一条曲线才像"绕了一圈回来"。
				const bulge = Math.max(horizontal ? src.height : src.width, 80) * 0.75;
				const ctrl = {
					x: (p0.x + p2.x) / 2 + out.x * bulge,
					y: (p0.y + p2.y) / 2 + out.y * bulge,
				};
				const STEPS = 7;
				const arc = [];
				for (let k = 1; k < STEPS; k++) {
					const u = k / STEPS;
					const mu = 1 - u;
					arc.push({
						x: mu * mu * p0.x + 2 * mu * u * ctrl.x + u * u * p2.x,
						y: mu * mu * p0.y + 2 * mu * u * ctrl.y + u * u * p2.y,
					});
				}
				tip = { pts: arc, x: p2.x, y: p2.y };
			} else {
				// 普通边：末端裁到目标框外。
				// 判据必须是几何的：回边在 dagre 内部被临时反向，points 的
				// 走向和 from→to 可能相反，按方向做数值回缩会把端点推进节点。
				tip = snapEnd(pts, x1, y1, x2, y2, dst, EDGE_GAP);
			}

			const path = svg("path", { d: pathFromPoints(tip.pts, x1, y1, tip.x, tip.y) });
			// 箭头跟随边的档位（剪枝→普通，走过 2 次→hot，3 次以上→hot2）
			const arrowFor = (e2) => {
				if (e2.muted) return "url(#fg-arrow)";
				const n = Math.max(e2.heat || 0, e2.times || 0, e2.cycle ? 2 : 0);
				if (n > 2) return "url(#fg-arrow-hot2)";
				if (n > 1) return "url(#fg-arrow-hot)";
				return "url(#fg-arrow)";
			};
			const markerRef = arrowFor(e);
			path.setAttribute("marker-end", markerRef);
			// 记下这条边连的是哪两个节点。
			// 一是方便排查（箭头方向不对时能直接看出是哪条边），
			// 二是让 E2E 能**对着真实的 from/to** 验证方向，
			// 而不是靠"离哪个节点最近"猜。
			path.dataset.from = e.from;
			path.dataset.to = e.to;
			path.dataset.port = e.port || "";
			// 记录吸附后的端点（dagre 坐标系）。排查"箭头悬空/线没连上"
			// 时可以直接读出来算距离，不用靠肉眼猜。
			path.dataset.tip = Math.round(tip.x) + "," + Math.round(tip.y);
			const cls = edgeClass(e);
			if (cls) path.setAttribute("class", cls);
			svgRoot.appendChild(path);
			edgeEls.push({
				from: e.from,
				to: e.to,
				port: e.port || "",
				el: path,
				path: path,
				marker: markerRef,
				// 只有**真的走过**的边才画出来。
				// times=0 表示"配置里有这条路，这次没走"（例如 lint-fix 走了
				// remaining，它的 --clean--> 分支就没走）。把它也画出来等于
				// 撒谎说这条分支被执行了。
				draw: (e.times || 0) > 0 && !e.muted,
			});

			edgePos.set(i, { x1, y1, x2, y2 });

			// 边标签：沿着实际路径找一个**不压节点、不压别的标签**的位置。
			// 之前固定放在 42% 处，问题是：那个点可能正好在某个节点的矩形里
			// （图上就出现标签压在卡片上、或者两个标签叠在一起）。标签是
			// 绝对定位的 DOM，和 SVG 不在一个坐标系里，所以只能自己算避让。
			// 策略：沿路径从中间往两边扫一串候选点，取第一个既不撞节点
			// 也不撞已放标签的。全撞就退回中间 —— 宁可挤也不丢信息。
			// 画不画标签只看两件事：
			//   · 这条边真有出口名可讲 —— 只有多出口（历史数据）才有；
			//     单出口的内部名固定是 out，界面上不表达它（对读者是噪音）
			//   · 这条路走过不止一次 —— ×N 是执行事实，必须看得见
			// 两个都不成立就不画：单出口且只走一次是绝大多数情况，
			// 以前这种情况会在每条线上都挂一个 out。
			if (e.port || e.times > 1) {
				// 非空的部分用单个空格拼："fixed ×2" / "×2" / "fixed"。
				// ×N 是**真实遍历次数**，环上那条边可能只走了一遍，那就
				// 老老实实不标 —— 靠颜色深浅表达"这段路会回来"就够了。
				const bits = [];
				if (e.port) bits.push(e.port);
				if (e.times > 1) bits.push("\u00d7" + e.times);
				const lb = div("flograph-edge-label" + edgeClass(e, true), bits.join(" "));
				// 挂在**实际画出来的那条线**上，不是 dagre 原始折线。
				// 回边会被绕成一条向外鼓的弧，几何和 pts 完全不同；拿 pts
					// `fixed` 标签悬在跑测试与部署预发中间，谁也不知道它属于
				// 哪条线）。
				const spot = pickLabelSpot(
					tip.pts,
					x1,
					y1,
					tip.x,
					tip.y,
					lb,
					nodeBoxes,
					labelBoxes,
				);
				lb.dataset.from = e.from;
				lb.dataset.to = e.to;
				lb.style.left = spot.x + "px";
				lb.style.top = spot.y + "px";
				viewport.appendChild(lb);
				labelEls.push(lb);
				edgeEls.push({
					from: e.from,
					to: e.to,
					port: e.port || "",
					el: lb,
					draw: (e.times || 0) > 0 && !e.muted,
				});
				labelBoxes.push({
					left: spot.x - spot.w / 2,
					right: spot.x + spot.w / 2,
					top: spot.y - spot.h / 2,
					bottom: spot.y + spot.h / 2,
				});
			}
		});

		// ---------- 5. 视图变换（缩放 + 平移） ----------
		const graphInfo = g.graph();
		const contentW = Math.max(graphInfo.width || 0, 1);
		const contentH = Math.max(graphInfo.height || 0, 1);

		let scale = 1;
		let tx = 0;
		let ty = 0;

		function applyTransform() {
			viewport.style.transform = `translate(${tx}px, ${ty}px) scale(${scale})`;
		}

		function fit(padding) {
			const pad = padding != null ? padding : 24;
			const box = container.getBoundingClientRect();
			if (!box.width || !box.height) return;
			const sx = (box.width - pad * 2) / contentW;
			const sy = (box.height - pad * 2) / contentH;
			// 不放大超过 1.15：小图放到最大会很怪
			// 缩放下限 0.42：图大时如果一路缩到底，字会小到读不了。
			// 宁可让它溢出（用户能拖/滚），也不要给出"看得见但看不清"的全景。
			scale = Math.min(sx, sy, 1.15);
			if (!Number.isFinite(scale) || scale <= 0) scale = 1;
			scale = Math.max(scale, 0.42);
			tx = (box.width - contentW * scale) / 2;
			ty = (box.height - contentH * scale) / 2;
			applyTransform();
		}

		function zoomBy(factor, cx, cy) {
			const box = container.getBoundingClientRect();
			const px = cx != null ? cx : box.width / 2;
			const py = cy != null ? cy : box.height / 2;
			const next = Math.min(2.5, Math.max(0.25, scale * factor));
			// 以鼠标位置为锚点缩放：先算该点在内容坐标下的位置，缩放后保持不动
			const innerX = (px - tx) / scale;
			const innerY = (py - ty) / scale;
			scale = next;
			tx = px - innerX * scale;
			ty = py - innerY * scale;
			applyTransform();
		}

		// ---- 拖拽平移 ----
		let dragging = false;
		let moved = false;
		let lastX = 0;
		let lastY = 0;

		function onDown(ev) {
			// 只响应左键；点在节点上也算拖拽（但要记住没移动，避免误触点击）
			if (ev.button !== 0) return;
			dragging = true;
			moved = false;
			lastX = ev.clientX;
			lastY = ev.clientY;
			container.classList.add("is-panning");
		}
		function onMove(ev) {
			if (!dragging) return;
			const dx = ev.clientX - lastX;
			const dy = ev.clientY - lastY;
			if (Math.abs(dx) > 2 || Math.abs(dy) > 2) moved = true;
			tx += dx;
			ty += dy;
			lastX = ev.clientX;
			lastY = ev.clientY;
			applyTransform();
		}
		function onUp() {
			dragging = false;
			container.classList.remove("is-panning");
		}

		container.addEventListener("mousedown", onDown);
		// move/up 挂 window：拖出容器外也要跟手
		window.addEventListener("mousemove", onMove);
		window.addEventListener("mouseup", onUp);

		// ---- 滚轮缩放 ----
		// 原来每个 wheel 事件一律 ×1.12，只看 deltaY 的正负。这手感很差：
		//   - 触控板一次双指手势会连发几十个 wheel 事件（deltaY 只有几像素），
		//     每个都乘 1.12 → 瞬间顶到上限，用户根本控制不住；
		//   - 鼠标滚轮 deltaY 常是 100 或 120，一次就跳 12%；
		//   - 而平滑滚轮（Firefox、部分 macOS）deltaY 是 1~3，得狂滚。
		// 正确做法是**按滚动量连续缩放**：把 deltaY 归一化到"行"，
		// 每行缩放 exp 曲线的固定比例。这样：
		//   - 同样的物理滚动距离，得到同样的缩放幅度（设备无关）
		//   - 触控板的连续小事件累加后正好等于一次大滚动，不会失控
		// 还要设一个上限：单个事件的 deltaY 可能极大（触控板甩一下 300+），
		// 直接指数化会把 scale 一次打到底。
		// 每"行"滚动的缩放强度（指数）：exp(0.12) ≈ 1.127，
		// 也就是滚一格 ≈ 12.7%，和原来 1.12 的手感接近，但**由滚动量决定**。
		const ZOOM_PER_LINE = 0.12;
		const MAX_LINES_PER_EVENT = 12; // 单事件最多折算 12 行

		// wheelLines 把 deltaY 折算成"行数"。
		// deltaMode：0=像素，1=行，2=页（浏览器按设备/系统设置给不同单位，
		// 不归一化的话同一个手势在不同机器上差几十倍）。
		function wheelLines(ev) {
			let dy = ev.deltaY;
			if (ev.deltaMode === 1) dy *= 16; // 行 → 像素（约 16px/行）
			else if (ev.deltaMode === 2) dy *= container.clientHeight || 800; // 页 → 像素
			let lines = dy / 100; // 100px 约等于"一行"
			if (lines > MAX_LINES_PER_EVENT) lines = MAX_LINES_PER_EVENT;
			if (lines < -MAX_LINES_PER_EVENT) lines = -MAX_LINES_PER_EVENT;
			return lines;
		}

		function onWheel(ev) {
			// 只拦纵向滚动来做缩放；横向滚轮（shift+滚轮、触控板横滑）留给浏览器
			if (Math.abs(ev.deltaY) < Math.abs(ev.deltaX)) return;
			ev.preventDefault();
			const lines = wheelLines(ev);
			if (!lines) return;
			const box = container.getBoundingClientRect();
			// 指数映射：滚 −1 行 → ×exp(0.12)，连续且可逆
			// （滚回同样距离能精确回到原来的比例，线性乘法做不到）
			const factor = Math.exp(-lines * ZOOM_PER_LINE);
			zoomBy(factor, ev.clientX - box.left, ev.clientY - box.top);
		}
		container.addEventListener("wheel", onWheel, { passive: false });

		// ---- 右下角缩放控制 ----
		// 全屏按钮放这里而不是让各页面自己在外层包一个容器：
		// 全屏要重排**这一个**容器（见 setFullscreen），页面拿不到内部
		// 的 fit()/scale，自己实现必然要复制一份状态机。
		const ctrl = div("flograph-ctrl");
		// 有没有"可播放的执行顺序"：源流向图没有执行数据，按钮点了也
		// 只会原地不动 —— 干脆不显示，别放一个不响的按钮。
		// `const beats = ...` 执行（同一个函数作用域，靠 TDZ 会炸），
		// 所以这里直接读 options。
		const canReplay = replaySteps(options.beats, options.root, options.nodes) >= 2;

		// 播放速度（1× / 0.5× / 2×）。
		// 默认 500ms/拍对 12 步的链路是"能看清"的节奏，但每个人的耐心
		// 不一样 —— 给个开关比替所有人拍板强。用文字而不是图标：速度
		// 本身没有公认图标，写了数字才不用猜。
		if (canReplay) {
			const SPEEDS = [1, 0.5, 2];
			const speedBtn = document.createElement("button");
			speedBtn.type = "button";
			speedBtn.dataset.fgAction = "speed";
			speedBtn.classList.add("fg-speed");
			const paintSpeed = () => {
				const txt = (revealSpeed === 1 ? "1" : String(revealSpeed)) + "\u00d7";
				speedBtn.textContent = txt;
				const title = tt("graph.speed", "播放速度") + " " + txt;
				speedBtn.title = title;
				speedBtn.setAttribute("aria-label", title);
			};
			paintSpeed();
			speedBtn.addEventListener("click", (ev) => {
				ev.stopPropagation();
				const i = SPEEDS.indexOf(revealSpeed);
				revealSpeed = SPEEDS[(i + 1) % SPEEDS.length] || 1;
				paintSpeed();
				// 换速度后立刻按新速度重播一遍：只改按钮文字的话，用户
				// 无法判断到底生效没有。
				playEnter(true);
			});
			ctrl.appendChild(speedBtn);
		}

		for (const [key, icon, title, fn] of [
			// 重播放**最左**：它和缩放是两类动作，混在中间容易误点。
			[
				"replay",
				"replay",
				tt("graph.replay", "重播动画"),
				() => playEnter(true),
			],
			["zoom-in", "zoom-in", tt("graph.zoom_in", "放大"), () => zoomBy(1.25)],
			["zoom-out", "zoom-out", tt("graph.zoom_out", "缩小"), () => zoomBy(1 / 1.25)],
			["fit", "fit", tt("graph.fit", "适应视图"), () => fit()],
			// 全屏默认**不放进工具栏**：调用方通常在卡片标题上还有一个
			// 带文字的「全屏」入口（更容易发现）。两个都放会看到两个
			// 形状相近的图标挨在一起，反而让人以为是重复按钮。
			// 需要工具栏版本时传 opts.showFullscreen。
			["fullscreen", "expand", tt("graph.fullscreen", "全屏"), () => toggleFullscreen()],
		]) {
			if (!canReplay && key === "replay") continue;
			if (key === "fullscreen" && !options.showFullscreen) continue;
			const b = document.createElement("button");
			b.type = "button";
			b.title = title;
			b.dataset.fgAction = key;
			// aria-label：按钮里只有图标，读屏软件需要一个名字
			b.setAttribute("aria-label", title);
			b.appendChild(ctrlIcon(icon));
			b.addEventListener("click", (ev) => {
				ev.stopPropagation();
				fn();
			});
			ctrl.appendChild(b);
		}
		container.appendChild(ctrl);

		// ---- 图例 ----
		// 图上有三重编码：图标 = 结构身份（源/管道/终点），颜色 = 执行状态，
		// 虚线 = 剪枝。不解释的话，用户只能靠猜 —— "哪个是 end" 本来就是个
		// 合理的问题，图应该自己回答。
		if (options.legend && options.legend.length) {
			const lg = div("flograph-legend");
			for (const item of options.legend) {
				const row = div("flograph-legend-row");
				row.appendChild(div("flograph-legend-icon " + (item.cls || ""), item.icon || ""));
				row.appendChild(div("flograph-legend-text", item.text || ""));
				lg.appendChild(row);
			}
			container.appendChild(lg);
		}

		// 全屏时左下角给一行操作提示。只在全屏显示：卡片里的日常状态不需要解释，
		// 而全屏后页面其它元素都被遮住了，没有提示用户只能靠猜（尤其 Esc 退出）。
		const fsHint = div("flograph-fullscreen-hint", tt("graph.fullscreen_hint", "滚轮缩放 · 拖动平移 · Esc 退出"));
		container.appendChild(fsHint);

		// ---- 全屏 ----
		// 为什么不直接用 Fullscreen API：
		//   ① 它是**异步且可被拒绝**的（用户手势外调用 / iframe 缺 allowfullscreen /
		//      iOS Safari 对非 video 元素直接不支持），失败时要回落到别的方案；
		//   ② 全屏后 Esc 由浏览器接管，退出事件不保证经过我们的代码。
		// 所以主路径是「伪全屏」：把容器从文档里**摘出来**挂到 body 上放满视口，
		// 关掉时按占位符的位置放回去。摘出来而不是只加 position:fixed，是因为
		// 祖先节点只要有一个 transform / filter / contain，fixed 的包含块就变成
		// 那个祖先，容器会被裁在卡片里（.reveal 块就带 transform + opacity 动画，
		// 这种坑在真实页面里非常容易踩到）。
		const fsPlaceholder = document.createElement("div");
		fsPlaceholder.className = "flograph-placeholder";
		fsPlaceholder.hidden = true;

		let fullscreen = false;
		// 退出全屏后要还原的样式与位置。容器平时是页面的静态结构，
		// 只有全屏期间才会被摘出去，所以必须把内联样式改回原样（不是清空：
		// 调用方可能给容器设过高度）。
		let fsRestore = null;

		function setFullscreen(on) {
			if (on === fullscreen) return;
			fullscreen = on;
			if (on) {
				// **先量再改样式**：容器已经在文档里，此刻它的 getBoundingClientRect()
				// 是卡片里的真实尺寸。要是先加 .is-fullscreen（position:fixed +
				// inset:0），再量就是整个视口的高度——占位符会变成一整屏高，
				// 退出全屏时页面会“多出一大块”（真实踩过）。
				const box = container.getBoundingClientRect();
				fsRestore = {
					parent: container.parentNode,
					next: container.nextSibling,
					style: container.getAttribute("style"),
					w: Math.round(box.width),
					h: Math.round(box.height),
				};
				// 占位符撑住原来的位置：容器被摘走后卡片会塌成 0 高，
				// 关掉全屏时页面就会“跳”到别处
				fsPlaceholder.style.width = fsRestore.w + "px";
				fsPlaceholder.style.height = fsRestore.h + "px";
				fsPlaceholder.hidden = false;
				if (container.parentNode) {
					container.parentNode.insertBefore(fsPlaceholder, container);
				}
				container.classList.add("is-fullscreen");
				document.body.appendChild(container);
				document.documentElement.classList.add("flograph-fullscreen-open");
			} else {
				document.documentElement.classList.remove("flograph-fullscreen-open");
				container.classList.remove("is-fullscreen");
				const r = fsRestore;
				if (r && r.parent) {
					if (r.next && r.next.parentNode === r.parent) {
						r.parent.insertBefore(container, r.next);
					} else {
						r.parent.appendChild(container);
					}
				}
				if (r && r.style == null) container.removeAttribute("style");
				else if (r) container.setAttribute("style", r.style);
				fsPlaceholder.remove();
				fsPlaceholder.hidden = true;
				fsRestore = null;
			}
			// 容器尺寸彻底变了（520px 卡片 → 视口大小），必须重排一次。
			// 放在下一帧：样式刚改，这一帧量到的还是旧尺寸。
			// 全屏是「要看全景」的意图，所以**强制** fit（忽略 userAdjusted），
			// 顺便把 userAdjusted 重置，否则退出全屏后 ResizeObserver 也不再自动适配。
			requestAnimationFrame(() => {
				if (!fullscreen && !container.isConnected) return;
				userAdjusted = false;
				fit();
				onFullscreenChange(fullscreen);
			});
		}

		function toggleFullscreen() {
			setFullscreen(!fullscreen);
		}

		function onFullscreenChange(v) {
			// 按钮和提示必须**分别**处理：工具栏全屏按钮可能不存在
			// （调用方在标题栏有自己的入口，见 options.showFullscreen），
			// 早期写法是 `if (!b) return;` —— 那一句会把下面的提示也跳过，
			// 于是没有工具栏按钮时，全屏后左下角的「Esc 退出」永远不出现。
			const b = ctrl.querySelector('[data-fg-action="fullscreen"]');
			if (b) {
				const title = v
					? tt("graph.exit_fullscreen", "退出全屏（Esc）")
					: tt("graph.fullscreen", "全屏");
				b.title = title;
				b.setAttribute("aria-label", title);
				// 图标也跟着换：全屏中显示「向内收」，提示点一下会退回去
				b.replaceChildren(ctrlIcon(v ? "collapse" : "expand"));
				b.classList.toggle("is-on", v);
			}
			if (fsHint) fsHint.classList.toggle("is-on", v);
		}

		// Esc 退出。keydown 挂 window：全屏时容器是 body 的直接子节点，
		// 但焦点可能在任何地方（点过按钮、选中过文字）。
		function onKeydown(ev) {
			if (!fullscreen) return;
			if (ev.key === "Escape") {
				ev.preventDefault();
				setFullscreen(false);
			}
		}
		window.addEventListener("keydown", onKeydown);
		// 必须在下面的 ResizeObserver 之前声明：回调里会读它，
		// 声明放在后面虽然靠事件循环能躲过 TDZ，但读代码的人躲不过。
		let userAdjusted = false;

		// 首次适配。等一帧：容器可能刚插入 DOM，尺寸还没算出来
		requestAnimationFrame(() => fit());

		// 字体就绪后再适配一次。
		// 缩放"和"字体到位后的缩放"一致，不会看着图自己跳一下。
		if (document.fonts && document.fonts.ready) {
			document.fonts.ready
				.then(() => {
					if (!userAdjusted && container.isConnected) fit();
				})
				.catch(() => {});
		}

		// 容器尺寸变化（窗口缩放 / 侧栏折叠）时重新适配
		let ro = null;
		if (typeof ResizeObserver === "function") {
			ro = new ResizeObserver(() => {
				// 只在用户没手动调整过时自动 fit，否则会打断操作
				if (!userAdjusted) fit();
			});
			ro.observe(container);
		}

		container.addEventListener("wheel", () => {
			userAdjusted = true;
		});
		container.addEventListener("mousedown", () => {
			userAdjusted = true;
		});

		// ---- 入场动画：一拍一拍地"跑"一遍这条链 ----
		// 为什么值得做：静态图看不出**顺序**。一条重试链最容易读错的地方
		// 就是"跑测试跑了三次、第三次才过" —— 而这正是排查时要看的。
		// 节拍的定义（options.beats，由 graphs.js 按**真实 startedAt** 排好）：
		// 一次任务执行 = 一拍。同一能力出现多次就占多拍 —— 重试因此看得见。
		// 每一拍内部分两段，这是"不生硬"的关键：
		//   0.00 拍  能力亮起（淡入 + 轻微放大）
		//   0.55 拍  它的出边开始**沿着路径画出来**（stroke-dashoffset）
		// 线比点晚半个拍子，视线就会跟着"能力 → 线 → 下一个能力"走。
		const beats = Array.isArray(options.beats) ? options.beats : [];
		const ROOT_ID = options.root || "";
		let enterTimer = null;
		// 真的播过动画没有（页面据此决定"下次切回来还要不要重播"）
		let animated = false;
		// 上一次实际用的每拍时长（_debug 暴露给 E2E，避免靠掐表判时序）
		let lastStepMs = 0;
		// 按 (from, port, to) 三者精确匹配，不是"这个节点的所有出边"：
		//   · analyze-pr --needs-fix--> run-tests 走过、--approved--> 没走过，
		//     只画前者，后者保持"配置里有、这次没走"的样子
		//   · run-tests --passed--> deploy-preview 只在**部署那一拍**才画，
		//     而不是第一次跑测试时就画完（那时候部署还早着）
		function drawIncoming(b) {
			for (const it of edgeEls) {
				if (!it.draw || !it.path) continue;
				if (it.from !== b.from || it.to !== b.cap) continue;
				if (b.port && it.port && it.port !== b.port) continue;
				drawEdge(it);
			}
		}

		// 根任务的入边是触发器的扇出（触发器没有"出口名"，只能按目标匹配）
		function drawFromRoot(cap) {
			for (const it of edgeEls) {
				if (!it.draw || !it.path) continue;
				if (it.from === ROOT_ID && it.to === cap) drawEdge(it);
			}
		}
		function resetReveal() {
			for (const el of nodeEls.values()) {
				el.classList.remove("is-pre", "is-pulse");
			}
			for (const it of edgeEls) {
				it.el.classList.remove("is-pre");
				if (it.path) {
					it.path.getAnimations().forEach((a) => a.cancel());
					delete it.path.dataset.animated;
					it.path.style.strokeDasharray = "";
					it.path.style.strokeDashoffset = "";
					if (it.marker) it.path.setAttribute("marker-end", it.marker);
				}
			}
		}

		// 点亮一个能力。已经亮过的再出现（重试）就"脉冲"一下，
		// 否则第二次执行在画面上完全没有痕迹。
		function lightNode(cap) {
			const el = nodeEls.get(cap);
			if (!el) return;
			if (el.classList.contains("is-pre")) {
				el.classList.remove("is-pre");
				return;
			}
			// 已经在图上了：轻轻地"再跳一下"
			el.classList.remove("is-pulse");
			void el.offsetWidth; // 强制重排，让动画能重新开始
			el.classList.add("is-pulse");
			setTimeout(() => el.classList.remove("is-pulse"), 480);
		}

		/**
		 * 把一条边"沿着路径画出来"。
		 *
		 * 用的是 SVG 描边动画的标准做法：`stroke-dasharray` 设成全长、
		 * `stroke-dashoffset` 从全长收到 0，线就从起点长到终点。
		 * （anime.js / GSAP / Motion One 画线也是这一招，底层完全一样。）
		 *
		 * **用 WAAPI（Element.animate）而不是手写 CSS transition**：
		 * 手写那版实测 `stroke-dashoffset` 从来没取过中间值（computed 一直是
		 * 0px、getAnimations() 为空），线是瞬间出现的 —— 因为"先开 transition
		 * 再设初值"时，初值那一跳会被过渡自己吃掉，浏览器最终只看到 0 → 0。
		 * WAAPI 明确给出 keyframes 和起止时间，不依赖样式提交时机。
		 */
		function drawEdge(it) {
			const path = it.path;
			const label = it.label;
			if (!path || path.dataset.animated === "1") {
				if (label) label.classList.remove("is-pre");
				return;
			}
			path.classList.remove("is-pre");
			// 记下"这条边真的被画过"，E2E 用它对照任务的父子关系，
			// 验证"没走过的分支不会被画出来"。
			path.dataset.animated = "1";

			const finish = () => {
				path.style.strokeDasharray = "";
				path.style.strokeDashoffset = "";
				if (it.marker) path.setAttribute("marker-end", it.marker);
				if (label) label.classList.remove("is-pre");
			};

			const len = path.getTotalLength ? path.getTotalLength() : 0;
			if (len > 0 && typeof path.animate === "function") {
				// 先把整条线"藏"进 dash 里，再交给 WAAPI 放出来
				path.style.strokeDasharray = String(len);
				path.style.strokeDashoffset = String(len);
				// 箭头等画完再出现，否则"线还没到、箭头先杵在那儿"
				if (it.marker) path.removeAttribute("marker-end");
				const anim = path.animate(
					[{ strokeDashoffset: String(len) }, { strokeDashoffset: "0" }],
					{ duration: 400, easing: "cubic-bezier(0.35, 0, 0.25, 1)", fill: "forwards" },
				);
				anim.onfinish = () => {
					anim.cancel(); // 清掉 forwards 填充，再把内联样式还回去
					finish();
				};
				return;
			}
			finish();
		}

		function playEnter(force) {
			// 自动播放尊重系统"减少动态效果"；用户亲手点重播则是明确意图，
			// 不该再被挡住 —— 否则开了那个设置的人永远看不到这个功能。
			if (
				!force &&
				window.matchMedia &&
				window.matchMedia("(prefers-reduced-motion: reduce)").matches
			) {
				return;
			}
			// 一步都不到就没有可播的顺序；触发器也算一步（见 replaySteps）。
			if (beats.length + (ROOT_ID && nodeEls.has(ROOT_ID) ? 1 : 0) < 2) return;

			if (enterTimer) {
				clearInterval(enterTimer);
				enterTimer = null;
			}
			resetReveal();

			// 每拍时长**不随步数压缩**。
			// 原来写的是"总时长压到 3s"，于是步数越多每拍越快 —— 12 步的
			// 重试链每拍只剩 231ms，人眼根本来不及看清"这一步是谁"。
			// 方向反了：步数多本来就该播得更久。
			// 500ms/拍 ≈ 看清一个节点 + 它那条线画出来的时间。总时长只在
			// 极端长的链路上才封顶（10s），避免几十步的图播成一个小电影。
			// 每拍固定时长，**不按总时长压缩**。
			// 这是这条动画的基本约定：一步的时间是固定的，
			// 所以图越复杂（步数越多）总时长就越长。
			// 反面做法（踩过）：先把总时长定成 10s，再 steps 均分 ——
			// 结果是链路越复杂每拍越短，最该看清的那条重试链反而播得最快。
			// "慢一点"的意思不是总时长固定，而是每一步都留够看的工夫。
			const BASE_STEP = 500;
			const speed = revealSpeed > 0 ? revealSpeed : 1;
			// "0.5×" 是**半速**，也就是每拍更**长** —— 所以要除，不是乘。
			const stepMs = Math.max(120, BASE_STEP / speed);
			lastStepMs = stepMs;

			// 先把所有元素压成"未执行"，再按绝对时间表逐条执行。
				// 一个 clearInterval 就能整体取消，不留孤儿回调。
			const actions = [];
			const push = (at, run) => actions.push({ at: at, run: run });

			// 第 0 拍：触发器。它是这条 trace 的起点，先亮它。
			if (ROOT_ID && nodeEls.has(ROOT_ID)) push(0, () => lightNode(ROOT_ID));

			// 之后的每一拍：**先画进入它的那条线**，半拍之后再点亮这个节点。
			// 这就是"能力 → 线慢慢染色 → 下一个能力"：线在两个节点之间
			// 长出来，节点在线的末端亮起。反过来的排法（先亮节点再画它的
			// 出边）会让"进入这个节点的线"早好几拍就画完了，看节点亮的
			// 那一刻没有任何线在动 —— 正是 issue #157 描述的观感。
			const groups = [];
			for (const b of beats) {
				const last = groups[groups.length - 1];
				if (last && last.from === b.from) last.beats.push(b);
				else groups.push({ from: b.from, beats: [b] });
			}
			groups.forEach((grp, i) => {
				const at = stepMs * (i + 1);
				const lead = at - stepMs * 0.6;
				push(lead, () => {
					for (const b of grp.beats) {
						if (ROOT_ID && !b.from) drawFromRoot(b.cap);
						else if (b.from) drawIncoming(b);
					}
				});
				push(at, () => {
					for (const b of grp.beats) lightNode(b.cap);
				});
			});

			// 只把**参与这次执行**的元素压暗。
			// 剪枝的节点/边（这次根本没走）全程保持它们本来的样式：它们本来
			// 就是"配置里有、这次没走"（虚线灰字），再压暗一次反而会让人
			// 在动画结束时看到它们"慢慢浮出来"，误以为最后又跑了一步。
			// beats 现在是一组对象（{cap, from, port}），不是能力 id 数组 ——
			// 直接 new Set(beats) 得不到任何 id，结果所有节点都不会被压暗，
			// 整个入场动画退化成"线在动、点不动"。必须取 .cap。
			const beatCaps = new Set(beats.map((b) => b.cap).filter(Boolean));
			if (ROOT_ID) beatCaps.add(ROOT_ID);
			for (const [id, el] of nodeEls) {
				if (beatCaps.has(id)) el.classList.add("is-pre");
			}
			for (const it of edgeEls) {
				if (it.draw) it.el.classList.add("is-pre");
			}

			container.classList.add("is-playing");
			animated = true;

			const total = stepMs * (groups.length + 1) + 520;
			const startedAt = Date.now();
			let cursor = 0;
			enterTimer = setInterval(() => {
				if (!container.isConnected) {
					clearInterval(enterTimer);
					enterTimer = null;
					return;
				}
				const elapsed = Date.now() - startedAt;
				while (cursor < actions.length && actions[cursor].at <= elapsed) {
					actions[cursor++].run();
				}
				if (elapsed >= total) {
					clearInterval(enterTimer);
					enterTimer = null;
					container.classList.remove("is-playing");
				}
			}, 40);
		}

		if (options.animate) playEnter();

		return {
			fit,
			zoomBy,
			// 全屏开关：页面也可以用（例如卡片标题上的「全屏」按钮），
			// 但主入口是右下角控件里的那一个按钮。
			setFullscreen,
			isFullscreen: () => fullscreen,
			// 重播入场动画（工具栏按钮用；页面也可以自己调）
			replay: () => playEnter(true),
			destroy() {
				if (enterTimer) {
					clearInterval(enterTimer);
					enterTimer = null;
				}
				// 销毁时如果在全屏状态，先把容器放回去：否则节点被清空、
				// 容器却还挂在 body 上占着整个视口，页面上会多出一块黑底。
				if (fullscreen) setFullscreen(false);
				window.removeEventListener("keydown", onKeydown);
				window.removeEventListener("mousemove", onMove);
				window.removeEventListener("mouseup", onUp);
				container.removeEventListener("wheel", onWheel);
				container.removeEventListener("mousedown", onDown);
				if (ro) ro.disconnect();
				container.replaceChildren();
				container.classList.remove("flograph");
			},
			// 暴露内部以便调试与 e2e 断言
			_debug: {
				nodes: () => nodes.map((n) => ({ id: n.id, label: n.label, kind: n.kind })),
				edges: () => edges.map((e) => ({ from: e.from, to: e.to, port: e.port })),
				fullscreen: () => fullscreen,
				animated: () => animated,
				revealStep: () => lastStepMs,
				scale: () => scale,
				contentSize: () => ({ w: contentW, h: contentH }),
			},
		};
	}

	// 播放速度：1 → 正常、0.5 → 慢、2 → 快。
	// 模块级，跨图重挂载保持用户的选择（切视图回来还是他选的那个速度）。
	let revealSpeed = 1;

	/** 十六进制色 + 透明度 → rgba()。支持 #rgb / #rrggbb。 */
	function hexA(hex, alpha) {
		const h = String(hex).replace("#", "");
		const full =
			h.length === 3
				? h[0] + h[0] + h[1] + h[1] + h[2] + h[2]
				: h.padEnd(6, "0").slice(0, 6);
		const r = parseInt(full.slice(0, 2), 16);
		const gg = parseInt(full.slice(2, 4), 16);
		const b = parseInt(full.slice(4, 6), 16);
		return `rgba(${r}, ${gg}, ${b}, ${alpha})`;
	}

	/* ============================================================
	 * Silk 皮肤 —— trace 页「图」视图（视觉基线：`web/ui.css` 的 `.flograph--silk` 段）
	 *
	 * **两个入口共用这张舞台**：trace 的链路图（taskChain，执行事实）与源详情页的
	 * 下游流向（capabilityFlow，配置预览）。差别只在 options.preview：
	 * 预览没有执行事实（所有边都描出、文案不说成败），但布局/丝带/回放
	 * 是同一套代码 —— 同一份配置在两页必须长得一样。
	 *
	 * 为什么另起一套渲染器，而不是给老图加一层皮肤：
	 *   · 老路径是「dagre 布局 + 整体 transform 缩放到容器内」，一条 11 节点的
	 *     链只能缩到 0.68，字小到读不了；Silk 是**绝对像素 1:1 的横向舞台**，
	 *     卡片固定 238×78，靠原生 overflow 滚动 + 相机跟随看右半张图。
	 *   · 分派点只在 mount() 顶部（options.silk），旧 dagre 渲染路径一个字不碰 ——
	 *     其它页面（如果有）仍可拿到原 FlowGraph。
	 *
	 * 与演示页的**有意差异**（契约 §12）：描边用 WAAPI + 实测长度（不用
	 * pathLength=1）；行分配用紧凑分层（演示页按叶子铺开，t9 要 4 行 = 592px）；
	 * 图标是生产 emoji（⚡◆◉○）；副标题是生产状态串；多回边分道；HUD 多图例 chip。
	 * ============================================================ */

	const SILK_CFG = {
		W: 238,
		H: 78,
		GX: 92,
		GY: 30,
		TRIGW: 198,
		PAD: 34,
		/* #369 · 手机档（视口 <820）：**同一张完整图**，只是几何缩小 + 流向改纵向。
		 * 卡片 168×54（图标 20 / 标题 11.5 / 副标题 10 / 序号 9，见 ui.css 的
		 * `.flograph--silk.is-vertical` 段），间距 GY 22（纵向）/ GX 18（同层兄弟的
		 * 横向间隔），连线与箭头同比例收细。
		 *
		 * 与旧「紧凑视图」的区别就在这一条：没有任何折叠/摘要/「还有 N」——手机上
		 * 画的仍是**完整链路**（每个节点 + 每条边 + 箭头），只是把 depth 轴从
		 * x 换成 y、row 轴从 y 换成 x。9 节点的链在 390 下宽度只有单列卡宽，
		 * 所以「不用横滚」是布局本身的结果，不是把内容藏起来。
		 *
		 * W 是**上限**：列数（同层兄弟）多的时候按容器实宽等比收窄（见 computeGeo），
		 * 保证 contentW ≤ 容器宽 —— 手机上永远不会出现「要横着拖才看得全」。 */
		/* 手机横向：卡片 148×58（桌面 238×78），GX 26 给「一条弧 + 箭头」留位。 */
		mobile: { W: 148, H: 58, GX: 26, GY: 20, TRIGW: 150, PAD: 14, MINW: 124, SIDE: 14, LANE: 16 },
		deskV: { W: 286, H: 78, GX: 56, GY: 26, TRIGW: 286, PAD: 28, MINW: 240, SIDE: 22, LANE: 22 },
	};
	// 每个实例一份 defs id 前缀：同一个页面里可能同时挂多张 silk 图
	// （事件流里展开多条链），固定 id 会让箭头/渐变互相串台。
	let silkSeq = 0;

	/** 状态色：丝带渐变终点用，与卡片 `--state` 同一套语义。 */
	function silkStatusColor(kind) {
		if (kind === "failed") return "var(--error)";
		if (kind === "end" || kind === "succeeded") return "var(--success)";
		if (kind === "running") return "var(--st-running)";
		return "var(--st-pending)";
	}

	/**
	 * 预览丝带的终点色：这里上色的是**结构身份**，不是执行状态。
	 *
	 * 源详情页没有任务，拿 status 色是编造事实；但丝带的终点色可以让读者
	 * 一眼看出「这条边流向一个终点 / 一个死端口 / 一个会继续派发的管道」。
	 * 与卡片上 `role-*` 的编码同源（graphs.js 把配置的 kind 直接传成 role）。
	 */
	function silkPreviewColor(kind) {
		if (kind === "end" || kind === "succeeded") return "var(--success)";
		if (kind === "unknown" || kind === "failed") return "var(--error)";
		if (kind === "deadport" || kind === "pruned") return "var(--faint)";
		return "var(--accent)"; // 管道：会继续往下派发
	}

	/** 回放时钟：<10s 给一位小数（6.8s），再长就整秒（31s）—— 与演示页一致。 */
	function silkFmtClock(sec) {
		const s = Number(sec) || 0;
		return s < 10 ? s.toFixed(1) + "s" : Math.round(s) + "s";
	}

	/**
	 * silkFill 把 locale 文案里的 `{n}` 这类占位符换成值。
	 *
	 * 为什么需要它：silk 条与 HUD 的文案以前是**硬编码中文**拼接的
	 * （`nodes.length + " 节点 · " + ...`），于是四语言页面上这几处永远说中文，
	 * 而且用的是契约里已经废弃的词（节点/连线）。改走 i18n key 之后
	 * 插值也得跟着走 —— 否则 key 里的 `{n}` 会原样显示给用户。
	 * 只替换已知的键名，不认识的占位符原样保留（词序不同的语言也不会丢内容）。
	 */
	function silkFill(tpl, vars) {
		return String(tpl == null ? "" : tpl).replace(/\{(\w+)\}/g, (m, k) =>
			Object.prototype.hasOwnProperty.call(vars, k) ? String(vars[k]) : m,
		);
	}

	/* #579：结论三态 —— 失败（红）> 未完成（黄）> 全部成功（绿）。只数失败会把「能力没部署、
	 * 任务永远 pending」画成绿色「全部成功」。数的是**拍**（一张任务卡一拍），不是图节点：
	 * 有底图时一个能力只有一个节点、状态取 worst()，同一能力的多张卡被折成 1 —— {done}/{n}
	 * 于是会说「全结束」而屏上还有 pending 卡（实测 4/5 vs 4/7）；拍也是「回放 Xs」的尺子。
	 * 预览没有执行事实，只落「预览完成」；一拍都没有时不落分母（见 silkDoneText）。
	 */
	function silkTally(beats) {
		const t = { failed: 0, ended: 0, pending: 0 };
		for (const b of beats || []) {
			const k = b && b.kind;
			if (k === "failed") t.failed += 1;
			else if (k === "end") t.ended += 1;
			else if (k === "pipe" || k === "running") t.pending += 1;
		}
		t.closed = t.failed + t.ended;
		t.tasks = t.closed + t.pending;
		t.state = t.failed ? "failed" : t.pending ? "pending" : "ok";
		return t;
	}

	function silkVerdict(tally, t) {
		if (!tally.tasks) return { text: "", cls: "" };
		if (tally.state === "failed") {
			return {
				text: silkFill(t("graph.silk_meta_failed", "{n} 个失败"), { n: tally.failed }),
				cls: "is-fail",
			};
		}
		if (tally.state === "pending") {
			return {
				text: silkFill(t("graph.silk_meta_pending", "{n} 个未完成"), { n: tally.pending }),
				cls: "is-warn",
			};
		}
		return { text: t("graph.silk_meta_ok", "全部成功"), cls: "" };
	}

	/** HUD 底部：回放结束 ≠ 任务完成 —— 分子终态任务、分母任务总数；没拍就不写分母（「0/0」把「没有任务」读成「全结束」）。 */
	function silkDoneText(tally, t) {
		if (!tally.tasks) return t("graph.silk_meta_done_none", "回放结束");
		const head = silkFill(t("graph.silk_meta_done", "回放结束 · {done}/{n} 个任务已结束"), {
			done: tally.closed,
			n: tally.tasks,
		});
		return tally.failed
			? head + " · " + silkFill(t("graph.silk_meta_failed", "{n} 个失败"), { n: tally.failed })
			: head;
	}

	function silkRunMeta(tally, t, totalSec) {
		return silkFill(t("graph.silk_meta_run", "{n} 个任务 · 回放 {t}"), {
			n: tally.tasks,
			t: silkFmtClock(totalSec),
		});
	}

	/** 落定结论的全部接线值：条上文案、灯类、HUD 底部、重播要清的类。 */
	function silkOutcome(preview, tally, t, barMetaPrefix) {
		const reset = ["is-fail", "is-warn"];
		if (preview) {
			const done = t("graph.silk_preview_done", "预览完成");
			return { meta: barMetaPrefix + " · " + done, cls: "", done: done, reset: reset };
		}
		const verdict = silkVerdict(tally, t);
		return {
			meta: verdict.text ? barMetaPrefix + " · " + verdict.text : barMetaPrefix,
			cls: verdict.cls,
			done: silkDoneText(tally, t),
			reset: reset,
		};
	}

	/** 从副标题（"succeeded · 4.8s · ×2"）里取时长段；没有就留空。 */
	function silkDurOf(sub) {
		const parts = String(sub == null ? "" : sub).split(" \u00b7 ");
		for (const p of parts) {
			const s = p.trim();
			if (/^\d+(\.\d+)?(ms|s|m\d+s?)$/.test(s)) return s;
		}
		return "";
	}

	/**
	 * 三次贝塞尔路由。整条 silk 的边**只有一种形状**（单段 cubic），
	 * 好处是采样/避让/标签取点都能用同一份数学，不用依赖 DOM 已经画出来。
	 */
	function silkCubic(x1, y1, c1x, c1y, c2x, c2y, x2, y2, kind) {
		return {
			kind: kind,
			x1: x1,
			y1: y1,
			c1x: c1x,
			c1y: c1y,
			c2x: c2x,
			c2y: c2y,
			x2: x2,
			y2: y2,
			d:
				"M" + x1 + " " + y1 + " C" + c1x + " " + c1y + " " + c2x + " " + c2y + " " + x2 + " " + y2,
		};
	}

	/** 三点求值：t=0 是起点（from 一侧），t=1 是终点（to 一侧）。 */
	function silkCubicAt(r, t) {
		const u = 1 - t;
		const a = u * u * u;
		const b = 3 * u * u * t;
		const c = 3 * u * t * t;
		const dd = t * t * t;
		return {
			x: a * r.x1 + b * r.c1x + c * r.c2x + dd * r.x2,
			y: a * r.y1 + b * r.c1y + c * r.c2y + dd * r.y2,
		};
	}

	/** 前向边（契约 §5.1 / 演示页 pathBezier）：|dy|<3 时走 S 波。 */
	function silkBezierRoute(x1, y1, x2, y2) {
		const k = Math.max(38, Math.abs(x2 - x1) * 0.44);
		if (Math.abs(y2 - y1) < 3) {
			const wave = Math.min(13, Math.max(6, Math.abs(x2 - x1) * 0.09));
			return silkCubic(x1, y1, x1 + k, y1 - wave, x2 - k, y2 + wave, x2, y2, "forward");
		}
		return silkCubic(x1, y1, x1 + k, y1, x2 - k, y2, x2, y2, "forward");
	}

	/**
	 * 窄档横向的前向边：**右边缘出线 → 左边缘入线**，一条短 S 曲线。
	 *
	 * 为什么不用 silkBezierRoute：那条是给桌面 92px 列间距写的（k 最少 38），
	 * 手机列间距只有 26px，控制点会越过目标、绕出一圈大弧 —— 也就是用户看到的
	 * 「连线怎么都从上面绕过去」。这里 k 跟着实际间隙走（上限 22），线在两张卡
	 * 之间的空隙里就走完，箭头直接指进下一张卡的左边。
	 */
	function silkHFlow(from, to) {
		const x1 = from.x + from.w;
		const y1 = from.y + from.h / 2;
		/* 终点比卡片左边再往外 2.5px：卡片 z-index 高于 svg，贴边画时箭头会被吃掉一半 */
		const x2 = to.x - 2.5;
		const y2 = to.y + to.h / 2;
		const gap = Math.max(6, x2 - x1);
		const k = Math.max(4, Math.min(gap * 0.5, 22));
		if (Math.abs(y2 - y1) < 3) {
			/* 同一行：微微起伏，避免和相邻边完全重合 */
			return silkCubic(x1, y1, x1 + k, y1 - k * 0.3, x2 - k, y2 + k * 0.3, x2, y2, "forward");
		}
		return silkCubic(x1, y1, x1 + k, y1, x2 - k, y2, x2, y2, "forward");
	}

	/**
	 * silkHFlow 的反向：目标在**左边**时，从左边出线、从目标右边进线。
	 * 缺了它，往左的相邻边只能退回 silkBandRoute（底出→顶入）—— 实测
	 * review→record 两卡水平只隔 92px、直连 107px，却绕成 331px 的 S 弧。
	 */
	function silkHFlowBack(from, to) {
		const x1 = from.x;
		const y1 = from.y + from.h / 2;
		const x2 = to.x + to.w + 2.5;
		const y2 = to.y + to.h / 2;
		const gap = Math.max(6, x1 - x2);
		const k = Math.max(4, Math.min(gap * 0.5, 22));
		if (Math.abs(y2 - y1) < 3) {
			return silkCubic(x1, y1, x1 - k, y1 - k * 0.3, x2 + k, y2 + k * 0.3, x2, y2, "forward");
		}
		return silkCubic(x1, y1, x1 - k, y1, x2 + k, y2, x2, y2, "forward");
	}

	/**
	 * 同列上行（x 重叠、目标在上方）：从 from 侧边出、沿列外侧 lane 上行。
	 * 走顶部弧每条占一道，11 条就把 TOP 顶到 688px；直线会穿过中间的兄弟。
	 */
	function silkColUp(from, to, lane, dir, laneStep) {
		const outLeft = dir < 0;
		const x1 = outLeft ? from.x : from.x + from.w;
		const y1 = from.y + from.h / 2;
		const x2 = outLeft ? to.x - 2.5 : to.x + to.w + 2.5;
		const y2 = to.y + to.h / 2;
		const span = 8 + lane * laneStep;
		const lx = outLeft ? Math.min(from.x, to.x) - span : Math.max(from.x + from.w, to.x + to.w) + span;
		const k = Math.max(10, Math.min(Math.abs(y1 - y2) * 0.35, 40));
		return silkCubic(x1, y1, lx, y1, lx, y2, x2, y2, "side");
	}

	/** 顶部弧（契约 §5.3）：回边 / 跨两行以上 / 同行后退。lane 决定弧高。 */
	function silkTopArc(from, to, lane) {
		const x1 = from.x + from.w / 2;
		const y1 = from.y;
		const x2 = to.x + to.w / 2;
		const y2 = to.y;
		const apex = Math.max(8, Math.min(y1, y2) - 62 - lane * 20);
		return silkCubic(x1, y1, x1, apex, x2, apex, x2, y2, "top");
	}

	/* ============================================================
	 * 纵向流向的两条路由（#369 · 手机档 <820）
	 *
	 * 横向档里「前向边」是左右出线、「回边」是顶部弧；把轴换到 y 之后，
	 * 这两件事必须各有对应的形状，否则要么连线穿过卡片，要么退回
	 * 「只画一根直线」的伪图。这里就是它们的纵向版本：
	 *
	 *   silkVFlow  前向边（目标在下方）：从**底边**出线、从**顶边**进线，
	 *              一条竖向 S 曲线（同列时退化为垂直线）。箭头在终点处
	 *              朝下 —— 这是纵向图里「流向」的主方向。
	 *   silkSideArc 回边 / 反向边 / 被节点挡住的跨层边：从卡片**侧边**出线，
	 *              沿着卡片列外侧的一条 lane 竖直上行，再从目标**顶边**
	 *              下来。终点切向仍然是「向下」，所以箭头依旧朝下 ——
	 *              和顶部弧在横向图里的角色一一对应（只是旋转了 90°）。
	 *              lane 用来给多条回边分道（沿用 EDGE_GAP，箭头不压节点）。
	 * ============================================================ */

	/** 纵向前向边：底边中点 → 顶边中点，竖向 S 曲线。 */
	function silkVFlow(from, to, GY) {
		const x1 = from.x + from.w / 2;
		const y1 = from.y + from.h;
		const x2 = to.x + to.w / 2;
		/* 终点比卡片顶边高 2.5px：卡片 z-index 比 svg 高，正好贴在边上时
		 * 三角箭头有一半被卡片底/边框盖掉。留这 2.5px 之后箭头整个落在
		 * 颜色更暗的空隙里，「箭头朝下」才看得见。 */
		const y2 = to.y - 2.5;
		/* 控制点长度：跟着垂直间距走、但**不超过半格**（超过就会在两端之间
		 * 互相越过，箭头附近会出现一撮多余的弧度）。同列时两点共线，公式
		 * 自然退化成一条直线。 */
		const gap = Math.abs(y2 - y1);
		const k = Math.max(6, Math.min(gap * 0.42, GY));
		return silkCubic(x1, y1, x1, y1 + k, x2, y2 - k, x2, y2, "vflow");
	}

	/**
	 * 纵向侧弧：侧边出线 → lane 上行 → 目标顶边进入（箭头朝下）。
	 * dir = 1 走左侧（卡片列之外），-1 走右侧。lane 是第几道（0 起）。
	 */
	function silkSideArc(from, to, lane, dir, laneStep) {
		const outLeft = dir > 0;
		const x1 = outLeft ? from.x : from.x + from.w;
		const y1 = from.y + from.h / 2;
		const x2 = to.x + to.w / 2;
		const y2 = to.y - 2.5; // 同 silkVFlow：让三角箭头完整露在卡片上方
		const span = EDGE_GAP + lane * laneStep;
		/* lane 的 x 落在「卡片列外侧 + 内边距里」：出线点本身也要让开
		 * EDGE_GAP，否则弧线会贴着卡片边框出发。 */
		const lx = outLeft ? Math.min(from.x, to.x) - span : Math.max(from.x + from.w, to.x + to.w) + span;
		/* 入线段的垂直长度：正好落在两行之间的空隙里，不压上/下一行。
		 * 末控制点取 (x2, y2-k) 而不是 (lx, y2-k)：切线方向决定 marker 的朝向，
		 * 用 lx 时终点切线只俯 ~9°，箭头几乎是横着插进目标顶边的（#369 实测）。 */
		const k = Math.max(12, laneStep * 0.9);
		return silkCubic(x1, y1, lx, y1, x2, y2 - k, x2, y2, "side");
	}

	/** 行间带（契约 §5.2）：跨一行但横向不够，从上行底边走到下行顶边。 */
	function silkBandRoute(from, to, GY) {
		const fromUpper = (from.row || 0) <= (to.row || 0);
		const up = fromUpper ? from : to;
		const low = fromUpper ? to : from;
		const ux = up.x + up.w / 2;
		const uy = up.y + up.h;
		const lx = low.x + low.w / 2;
		const ly = low.y;
		const c = Math.max(4, GY * 0.6);
		return fromUpper
			? silkCubic(ux, uy, ux, uy + c, lx, ly - c, lx, ly, "band")
			: silkCubic(lx, ly, lx, ly - c, ux, uy + c, ux, uy, "band");
	}

	/**
	 * 同层跨列绕行（对契约 §5 的**受控补充**，见交付报告）：
	 * 同一行、往前走、但中间隔着别的卡片时，§5.1 的 S 波会直接穿过它们 ——
	 * 那会撞上 §11.4「边不穿过无关节点」。做法是把弧抬到**行间空白带**里：
	 * 有下一行就从两张卡的下边绕，否则从上边绕。曲线 y 全程落在空白带内。
	 */
	function silkRowBandRoute(from, to, maxRow, GY) {
		const below = (from.row || 0) < maxRow;
		const x1 = from.x + from.w / 2;
		const x2 = to.x + to.w / 2;
		const off = Math.max(8, GY - 4);
		if (below) {
			const y1 = from.y + from.h;
			const y2 = to.y + to.h;
			const band = y1 + off;
			return silkCubic(x1, y1, x1, band, x2, band, x2, y2, "row-band");
		}
		const y1 = from.y;
		const y2 = to.y;
		const band = y1 - off;
		return silkCubic(x1, y1, x1, band, x2, band, x2, y2, "row-band");
	}

	// lab 的线框图标（ICONS 1150-1165）。Silk 卡片只画 SVG；emoji 字形保留在
	// 一个视觉隐藏 span 里，E2E 仍能读到 ⚡/◆/◉ 的 textContent 契约。
	const SILK_ICON_PATHS = {
		bolt: '<path d="M13 2 3 14h7l-1 8 10-12h-7l1-8z"/>',
		box: '<path d="M21 8 12 3 3 8v8l9 5 9-5V8z"/><path d="m3 8 9 5 9-5M12 13v8"/>',
		terminal: '<path d="M4 5h16v14H4z"/><path d="m8 9 3 3-3 3M13 15h4"/>',
		check: '<path d="M20 6 9 17l-5-5"/>',
		spark: '<path d="M12 3v4M12 17v4M3 12h4M17 12h4M5.6 5.6l2.8 2.8M15.6 15.6l2.8 2.8M18.4 5.6l-2.8 2.8M8.4 15.6l-2.8 2.8"/>',
		bell: '<path d="M18 8a6 6 0 1 0-12 0c0 7-3 9-3 9h18s-3-2-3-9M10 21h4"/>',
	};
	function silkIcon(name) {
		const s = svg("svg", {
			viewBox: "0 0 24 24",
			fill: "none",
			stroke: "currentColor",
			"stroke-width": "1.8",
			"stroke-linecap": "round",
			"stroke-linejoin": "round",
			"aria-hidden": "true",
		});
		s.innerHTML = SILK_ICON_PATHS[name] || SILK_ICON_PATHS.box;
		return s;
	}
	function silkCapIcon(name) {
		if (/echo|script|change|log/.test(name)) return "terminal";
		if (/test|deploy/.test(name)) return "check";
		if (/analy|lint|fix/.test(name)) return "spark";
		if (/report|alert|notify/.test(name)) return "bell";
		return "box";
	}

	/**
	 * mountSilk —— trace 图视图的 Silk 渲染器。
	 *
	 * 契约 §4–§10 逐条落地：紧凑分层布局（确定性）、4 层丝带 + 主 path、
	 * 三种路由（+ 同层跨列绕行）、×N 标签、loop badge、心跳式回放、
	 * 35px HUD、原生滚动相机、伪全屏、返回面与 _debug。
	 */
	function snapshotPositions(container) {
		const out = new Map();
		const sizerEl = container.querySelector(".flograph-sizer");
		out.canvasW = sizerEl ? sizerEl.getBoundingClientRect().width : 0;
		const nodes = container.querySelectorAll(".wf-node");
		for (const el of nodes) {
			const cap = el.dataset.cap;
			if (!cap) continue;
			const r = el.getBoundingClientRect();
			const rec = out.get(cap) || { rects: [], expanded: false };
			rec.rects.push(r);
			if (el.classList.contains("is-expanded")) rec.expanded = true;
			out.set(cap, rec);
		}
		return out;
	}

	function mountSilk(container, opts) {
		const options = opts || {};
		const prevSnap = options.flipFrom || null;
		const carryZoom = options.carryZoom || null;

		// preview = 配置预览（源详情页）。与 trace 的**唯一**区别在
		// 「没有执行事实」：所有边都要描出来（预览就是看全部流向），
		// 文案也不能说"全部成功"。播放/布局/丝带仍是同一套代码。
		const preview = options.preview === true;

		// 文案：与 mount() 同一套回退顺序（options.t → 注入字典 → 中文默认）。
		const tt = (k, d) => {
			if (typeof options.t === "function") {
				const v = options.t(k, d);
				if (v && v !== k) return v;
			}
			const dict = window.AnotifyI18n;
			if (dict && dict[k]) return dict[k];
			return d || k;
		};

		/* ---- 轴向开关（#369）---------------------------------------------------
		 * 判定只有一条：**视口** <820（= ui.css 的「内容档」`max-width: 819.98px`）。
		 * 阈值取 819.98 而不是 820：`max-width: 820px` 与 `min-width: 821px` 之间会
		 * 留出 820.5px 这种“两边都不匹配”的半开带 —— JS 说横向、CSS 说纵向。
		 * 为什么是 820 而不是 640：#384 的验收口径是 390 / 360 / **768** 三档，768
		 * 竖屏平板上完整图横向仍是 2.7 屏，没有第二块屏可以横过去。
		 * 改阈值时两处要一起动：本函数 + ui.css 里 819.98 的「内容档」媒体查询
		 * （#369 的纵向样式按 .is-vertical 走，不再自带媒体查询，所以不是三处；
		 * 热力图的 640 窄档是另一个断点，与本阈值无关）。
		 * 读**视口**不读容器宽：伪全屏下容器就是视口，且 relayout() 会在伪全屏那段
		 * 初始化之前跑一次（挂载期）—— 读 class/媒体查询不会撞 TDZ。 */
		const VERTICAL_MQ = "(max-width: 819.98px)";
		/* 用户裁决（第二轮，覆盖上一轮）：
		 *   「手机上这个应该和电脑上一样，横向的，就是大小，线粗和现在一样细一点」
		 * 所以**纵向布局不再启用** —— 手机上仍是 depth→x 的横向排布，
		 * 只是换成窄几何（SILK_CFG.mobile）+ 细线。computeGeoVertical 暂时保留
		 * 但不再被调用（后续清理单独做，避免这次改动面过大）。 */
		/**
		 * 纵向排布：10 节点横排 2508px 在 1392px 视口只能缩到 0.52，竖排后
		 * 每行一个节点、横向不再溢出。opts.vertical 显式指定，'auto' 按宽度判断。 */
		function isVertical() {
			if (options.vertical === true) return true;
			if (options.vertical === false) return false;
			return false;
		}
		function isNarrow() {
			return !!(window.matchMedia && window.matchMedia(VERTICAL_MQ).matches);
		}

		const uid = "slk" + ++silkSeq;
		let nodes = (options.nodes || []).map((n) => Object.assign({}, n));
		/**
		 * hidePruned：未执行分支默认不参与布局 —— 它们占 11 行会把走过的链挤到
		 * 最底层、横向拉到 2508px（画布 2576×2844 / 视口 1110×564）。CSS 隐藏
		 * 只解决看不见、解决不了占位。 */
		let hidePruned = options.hidePruned !== false;
		const allNodes = nodes;
		const prunedIdSet = new Set(
			nodes.filter((n) => n.kind === "pruned" && n.dead !== false).map((n) => n.id),
		);
		if (hidePruned) {
			nodes = nodes.filter((n) => !prunedIdSet.has(n.id));
		}
		const nodeById = new Map();
		for (const n of nodes) nodeById.set(n.id, n);
		const ROOT_ID = options.root || "";
		const trigger = nodeById.get(ROOT_ID) || null;
		const beats = Array.isArray(options.beats) ? options.beats.filter((b) => b && b.cap) : [];

		// 执行事实：首次执行拍号（0 起）与执行次数。步号/脉冲次数都从这里来，
		// 不猜数组下标 —— 「跑测试跑了三次」就是三次拍。
		const firstExec = new Map();
		beats.forEach((b, i) => {
			if (!firstExec.has(b.cap)) firstExec.set(b.cap, i);
		});
		const beatCaps = new Set(Array.from(firstExec.keys()));
		const execKey = (id) => (firstExec.has(id) ? firstExec.get(id) : 1e9);
		const stepNoOf = (id) => (firstExec.has(id) ? firstExec.get(id) + 1 : 0);
		const tally = silkTally(beats);
		const totalSec = beats.length * 0.5;
		const reduceNow = () =>
			!!(window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches);

		// ---- 边：muted / 回边 / 是否走过 -----------------------------------
		// `walked` 是「这次真的走过」的唯一判据：既不是 muted，又走过至少一次。
		// 没走过的边一律按底图（is-muted）画 —— §11.2 的「动画刚开始没有没走过
		// 却亮着的边」就靠这一条；只要有一条没走过的边漏了 is-muted，那条断言必红。
		const edgeItems = [];
		(options.edges || []).forEach((raw, i) => {
			const e = Object.assign({}, raw);
			const from = nodeById.get(e.from);
			const to = nodeById.get(e.to);
			if (!from || !to) return;
						const times = Number(e.times) || 0;
			// 预览没有执行次数（每条边只走一遍）：所有边都参与描出。
			// muted 在预览里只表示「配置上到不了任何地方」，它仍是一条
			// 真实的边，应该看得到流向（灰点自己的样式会保留这一点）。
			const walked = preview ? true : e.muted !== true && times > 0;
			edgeItems.push({
				i: i,
				from: e.from,
				to: e.to,
				port: e.port || "",
				times: times,
				heat: Number(e.heat) || 0,
				loopback: e.loopback === true,
				fromNode: from,
				toNode: to,
				walked: walked,
				muted: !walked,
				layers: [],
				label: null,
				badge: null,
				badgeCx: 0,
				badgeCy: 0,
				route: null,
			});
		});

		// ---- 外壳 DOM（契约 §9） -------------------------------------------
		container.replaceChildren();
		container.classList.add("flograph", "flograph--silk");
		// preview 只是一个渲染作用域开关（结构身份色 / HUD 文案），
		// 不进 spec —— spec 描述的是拓扑事实，与“这是预览”无关。
		container.classList.toggle("is-preview", preview);
		container.classList.remove("is-playing");

		const bar = div("flograph-bar");
		const barDot = document.createElement("i");
		barDot.className = "flograph-bar-dot";
		const barId = document.createElement("span");
		barId.className = "flograph-bar-id";
		barId.textContent = trigger ? String(trigger.label || "") : "";
		// 结论要等回放跑完才落定（settleBar）：第一帧就写「全部成功」会让人把描到
		// 一半的图当成缺线。播放期间只说规模与时长；预览没有执行事实，不说是非，
		// 只说「N 个能力 · M 条下游」/「预览完成」。两边都走 i18n key：硬编码中文
		// 会让 en/ja/es 页面永远读出一句中文。
		const barMeta = document.createElement("span");
		barMeta.className = "flograph-bar-meta";
		const barMetaPrefix = preview
			? silkFill(tt("graph.silk_meta_preview", "{n} 个能力 · {m} 条下游"), {
					n: nodes.length,
					m: edgeItems.length,
				})
			: silkRunMeta(tally, tt, totalSec);
		const outcome = silkOutcome(preview, tally, tt, barMetaPrefix);
		const barMetaFinal = outcome.meta;
		barMeta.textContent = barMetaPrefix;
		let barSettled = false;
		const settleBar = () => {
			if (barSettled) return;
			barSettled = true;
			barMeta.textContent = barMetaFinal;
			// 灯与文案一起落定，播放期间保持中性；绿点只属于「全部成功」。
			if (outcome.cls) barDot.classList.add(outcome.cls);
		};
		const barSpacer = document.createElement("span");
		barSpacer.className = "flograph-bar-spacer";
		const ctrl = div("flograph-ctrl");
		bar.appendChild(barDot);
		bar.appendChild(barId);
		bar.appendChild(barMeta);
		bar.appendChild(barSpacer);
		bar.appendChild(ctrl);
		container.appendChild(bar);

		const body = div("flograph-body");
		const scroll = div("flograph-scroll");
		scroll.tabIndex = 0;
		scroll.setAttribute("role", "region");
		scroll.setAttribute(
			"aria-label",
			// 纵向档（#369）整图按内容高度展开、跟页面一起滚，没有"左右平移"这回事。
			isVertical()
				? tt("graph.silk_region_v", "任务链")
				: tt("graph.silk_region", "任务链；可拖动，或使用左右方向键平移"),
		);
		// sizer 撑出「缩放后的可见尺寸」，让 scroll 的可滚范围正确；
		// canvas 自己保持内容原尺寸、只用 transform 缩放（避免双重缩放）。
		const sizer = div("flograph-sizer");
		const canvas = div("flograph-canvas");
		sizer.appendChild(canvas);
		scroll.appendChild(sizer);
		body.appendChild(scroll);

		/* ---- 横向溢出提示（IDX-3）---------------------------------------
		 * 内容 1916px 装进 1068px 的卡片时，右侧节点被裁掉、旧实现只靠一层
		 * 13px 的 mask 渐隐 + 一条几乎看不见的滚动条 —— 看上去像「图只画到这里」。
		 * 这里补三个**真实可见**的信号（都不改 overflow：R8 要求容器真能滚）：
		 *   ① 两端渐隐层，到边即消失（scrollLeft 到位后 .is-on 撤掉）；
		 *   ② 底部「← 可横向拖动 →」小字，滚过一次就淡出（.is-h-scrolled）；
		 *   ③ 更亮的滚动条拖块（在 ui.css 里给 .flograph-scroll 抬到 text 28%）。
		 * 全部在 syncOverflow 里按实测 scrollWidth/clientWidth 切换。 */
		const panHint = div(
			"flograph-pan-hint",
			tt("uxaudit.shell.pan_hint", "← 可横向拖动 →"),
		);
		body.appendChild(panHint);

		let overflowRaf = 0;
		function syncOverflow() {
			if (overflowRaf) return;
			overflowRaf = requestAnimationFrame(() => {
				overflowRaf = 0;
				if (!container.isConnected) return;
				const max = scroll.scrollWidth - scroll.clientWidth;
				const over = max > 2;
				container.classList.toggle("is-h-overflow", over);
				/* 纵向溢出时取消垂直居中（见 ui.css 的 .is-t-overflow） */
				container.classList.toggle("is-t-overflow", scroll.scrollHeight - scroll.clientHeight > 2);
				/* 两端渐隐用 mask（.can-left / .can-right）：到边即撤，
				 * 让用户看得出「这里真的到底了」。 */
				scroll.classList.toggle("can-left", over && scroll.scrollLeft > 4);
				scroll.classList.toggle(
					"can-right",
					over && scroll.scrollLeft < max - 4,
				);
			});
		}
		function onScrollOverflow() {
			syncOverflow();
		}
		scroll.addEventListener("scroll", onScrollOverflow, { passive: true });
		/* 「已经会拖了」只能由**用户动作**判定：回放时脚本自己会把内容居中
		 * （scrollLeft 从 0 直接跳到 569），拿 scrollLeft>0 当信号会让提示一出现
		 * 就消失。所以只认指针/滚轮/方向键。 */
		const markPanned = () => container.classList.add("is-h-scrolled");
		scroll.addEventListener("pointerdown", markPanned, { passive: true });
		scroll.addEventListener("wheel", markPanned, { passive: true });
		scroll.addEventListener(
			"keydown",
			(ev) => {
				if (ev.key === "ArrowLeft" || ev.key === "ArrowRight") markPanned();
			},
			{ passive: true },
		);
		/* 可横滚的**文案证据**（#384）：e2e 的白名单断言要求「白名单内的滚动容器
		 * 必须有可见提示」；pan-hint 是视觉提示，这个属性是同一句提示的语义副本
		 * （读屏 + 机械断言都能读到它）。 */
		scroll.setAttribute("data-scroll-hint", panHint.textContent || "");

		/* 手机上不再有「紧凑视图」（#369 用户裁决）：<820 画的就是同一张完整图，
		 * 只是流向改纵向、几何缩小。这里没有任何折叠/摘要/展开态 —— 节点、连线、
		 * 箭头本来就是全画出来的，读者不需要再点一次才「看到剩下的」。 */

		container.appendChild(body);

		const hud = div("flograph-hud");
		const hudClock = document.createElement("span");
		hudClock.className = "hud-clock";
		const hudTrack = document.createElement("span");
		hudTrack.className = "hud-track";
		const hudFill = document.createElement("i");
		hudTrack.appendChild(hudFill);
		const hudActive = document.createElement("span");
		hudActive.className = "hud-active";
		hud.appendChild(hudClock);
		hud.appendChild(hudTrack);
		hud.appendChild(hudActive);
		// lab 的 HUD 只有两项：任务路径 / 失败任务。7 行完整图例是产品契约
		// （E2E 逐行读 textContent），但不再挤进 35px HUD——放到容器里做
		// 视觉隐藏的无障碍副本，HUD 才能像演示一样留出进度条空间。
		const hudLegend = div("hud-legend");
		const hudPath = document.createElement("span");
		const hudPathDot = document.createElement("i");
		hudPathDot.className = preview ? "lg-flow" : "lg-ok";
		hudPath.appendChild(hudPathDot);
		hudPath.appendChild(document.createTextNode(tt("graph.hud_path", "任务路径")));
		const hudFail = document.createElement("span");
		const hudFailDot = document.createElement("i");
		hudFailDot.className = preview ? "lg-pruned" : "lg-bad";
		hudFail.appendChild(hudFailDot);
		// 预览没有「执行 / 失败」：两颗灯分别说「流向」与「没接下游的出口」。
		// 文案与灰点卡片的副标题同一个 key —— 同一个概念在同一屏里说两个词，
		if (preview) {
			hudPath.lastChild.textContent = tt("graph.hud_flow", "下游流向");
			hudFail.appendChild(
				document.createTextNode(tt("sources.flow.dead_port", "未接下游能力")),
			);
		} else {
			hudFail.appendChild(document.createTextNode(tt("graph.hud_fail", "失败任务")));
		}
		hudLegend.appendChild(hudPath);
		hudLegend.appendChild(hudFail);
		hud.appendChild(hudLegend);

		/* 图例开关（IDX-3 ②）：7 行图例以前是 1×1px 的视觉隐藏副本，
		 * 用户永远看不到。这里给 HUD 加一个「图例」按钮，点开就是完整 7 行
		 * （面板在卡片右下角，不压丝带）；文案一个字没改，E2E 仍读得到。 */
		const legendBtn = document.createElement("button");
		legendBtn.type = "button";
		legendBtn.className = "flograph-legend-btn";
		legendBtn.setAttribute("aria-haspopup", "true");
		legendBtn.setAttribute("aria-expanded", "false");
		legendBtn.textContent = tt("uxaudit.shell.legend_toggle", "图例");
		hud.appendChild(legendBtn);
		container.appendChild(hud);

		const legendBox = div("flograph-legend");
		for (const item of options.legend || []) {
			const row = div("flograph-legend-row");
			row.appendChild(div("flograph-legend-icon " + (item.cls || ""), item.icon || ""));
			row.appendChild(div("flograph-legend-text", item.text || ""));
			legendBox.appendChild(row);
		}
		container.appendChild(legendBox);

		let legendOpen = false;
		const onLegendDocClick = (ev) => {
			if (!legendOpen) return;
			if (legendBox.contains(ev.target) || legendBtn.contains(ev.target)) return;
			setLegendOpen(false);
		};
		function setLegendOpen(open, focusBtn) {
			legendOpen = !!open;
			legendBox.classList.toggle("is-open", legendOpen);
			legendBtn.setAttribute("aria-expanded", legendOpen ? "true" : "false");
			if (legendOpen) document.addEventListener("click", onLegendDocClick, true);
			else document.removeEventListener("click", onLegendDocClick, true);
			if (!legendOpen && focusBtn) legendBtn.focus();
		}
		legendBtn.addEventListener("click", (ev) => {
			ev.stopPropagation();
			setLegendOpen(!legendOpen);
		});
		const onLegendKey = (ev) => {
			if (ev.key !== "Escape" || !legendOpen) return;
			ev.preventDefault();
			setLegendOpen(false, true);
		};
		document.addEventListener("keydown", onLegendKey);

		const fsHint = div(
			"flograph-fullscreen-hint",
			tt("graph.fullscreen_hint", "滚轮缩放 · 拖动平移 · Esc 退出"),
		);
		container.appendChild(fsHint);

		// ---- SVG（defs 一次生成，边按 spec 顺序建） ------------------------
		const svgRoot = svg("svg", { class: "flograph-svg" });
		const defs = svg("defs");
		svgRoot.appendChild(defs);
		canvas.appendChild(svgRoot);

		// 箭头：每实例唯一 id（同页多实例不会串）
		const arrowId = "sl-arrow-" + uid;
		// 原来 5.2px 的实心三角在 4 层边 + 柔光里几乎看不见方向。放大到 11px，
		// 改「开口 V 形 + 底部填充」：尖端锐利、尾部收窄，方向一眼可辨；
		// markerUnits 用 userSpaceOnUse，缩放视图时箭头跟着画面等比放大。
		const arrowMarker = svg("marker", {
			id: arrowId,
			viewBox: "0 0 12 12",
			refX: "10",
			refY: "6",
			markerWidth: "11",
			markerHeight: "11",
			markerUnits: "userSpaceOnUse",
			orient: "auto",
		});
		arrowMarker.appendChild(
			svg("path", {
				d: "M1 1 L11 6 L1 11 L3.6 6 Z",
				fill: "var(--accent)",
				"fill-opacity": ".95",
				stroke: "var(--bg)",
				"stroke-width": ".8",
				"stroke-linejoin": "round",
			}),
		);
		defs.appendChild(arrowMarker);

		// 柔光 filter：id 带 uid；另外补一份固定 id `sl-soft`，
		// 万一 CSS 照抄演示页的 `filter: url(#sl-soft)` 也能解析（内容完全一致，
		// 多实例重复 id 在这里无害）。
		const mkSoft = (id) => {
			const f = svg("filter", {
				id: id,
				x: "-30%",
				y: "-30%",
				width: "160%",
				height: "160%",
			});
			f.appendChild(svg("feGaussianBlur", { stdDeviation: "5" }));
			defs.appendChild(f);
		};
		mkSoft("sl-soft-" + uid);
		if (!document.getElementById("sl-soft")) mkSoft("sl-soft");

		// ---- 卡片（契约 §6） ----------------------------------------------
		const nodeEls = new Map();
		const clickable = [];
		let dragMoved = false;
		for (const n of nodes) {
			const kind = n.kind || "pipe";
			const isRoot = n.id === ROOT_ID;
			const pruned = n.kind === "pruned" && n.dead !== false;
			const participates = isRoot || beatCaps.has(n.id);

			const el = div("wf-node sl-node is-" + kind);
			el.dataset.nodeId = n.id;
			if (isRoot) el.classList.add("is-trigger");
			if (pruned) el.classList.add("is-pruned");
			if (n.role === "deadport") el.classList.add("is-deadport");
			if (n.role) el.classList.add("role-" + n.role);
			// 内联状态色：badge = 能力自定义状态色；accent 同时覆盖竖条与图标底。
			// 剪枝 / deadport 不设（它们走 CSS 的 --faint，"这次没走"要有区别）。
			if (!pruned && n.badge) el.style.setProperty("--state", String(n.badge));
			if (!pruned && n.accent) {
				el.style.setProperty("--state", String(n.accent));
				el.style.setProperty("--accent", String(n.accent));
			}

			// 视觉用 lab 的线框 SVG；emoji 字形放进视觉隐藏 span，
			// 保住 E2E 的 textContent === ⚡/◆/◉ 契约。
			const icon = div("wf-node-icon n-icon");
			const glyph = document.createElement("span");
			glyph.className = "silk-glyph";
			glyph.textContent = n.icon || "◆";
			glyph.setAttribute("aria-hidden", "true");
			const iconName = isRoot
				? "bolt"
				: n.role === "end"
					? "check"
					: pruned || n.role === "deadport"
						? "box"
						: silkCapIcon(String(n.label || n.id));
			icon.appendChild(silkIcon(iconName));
			icon.appendChild(glyph);
			const main = div("n-main");
			main.appendChild(nodeTitle("wf-node-title n-title", n.label || n.id));
			const subText = n.sub == null ? "" : String(n.sub);
			main.appendChild(div("wf-node-sub n-sub", subText));
			const side = div("n-side");
			let stepTxt = "--";
			if (isRoot) stepTxt = "SRC";
			else if (stepNoOf(n.id)) stepTxt = String(stepNoOf(n.id)).padStart(2, "0");
			side.appendChild(div("n-step", stepTxt));
			const durTxt = isRoot
				? preview
					? "" // 预览没有「本次耗时这回事」
					: beats.length
						? silkFmtClock(totalSec)
						: ""
				: silkDurOf(subText);
			side.appendChild(div("n-dur", durTxt));
			// 剪枝 / 触发器不画状态点：一个没执行、一个是"源"，都没有"这次的状态"。
			if (!pruned && !isRoot) side.appendChild(div("wf-node-dot n-dot"));

			el.appendChild(icon);
			el.appendChild(main);
			el.appendChild(side);
			el.title = (n.label || n.id) + (subText ? " \u00b7 " + subText : "");

			if (n.attempts > 1 && n.cap) {
				el.classList.add("has-attempts");
				const isOpen = n.expanded === true;
				el.classList.toggle("is-expanded", isOpen);
				const chip = div(
					"n-attempts",
					isOpen ? "\u25be \u6536\u8d77" : "\u25b8 " + (n.attempts - 1) + " \u6b21\u91cd\u8bd5",
				);
				chip.title = isOpen
					? "\u70b9\u51fb\u6536\u8d77\uff0c\u56de\u5230\u5355\u4e2a\u8282\u70b9"
					: "\u70b9\u51fb\u67e5\u770b\u8fd9\u4e2a\u80fd\u529b\u7684\u6bcf\u6b21\u5c1d\u8bd5";
				chip.setAttribute("role", "button");
				chip.tabIndex = 0;
				chip.addEventListener("keydown", (ev) => {
					if (ev.key !== "Enter" && ev.key !== " " && ev.key !== "Spacebar") return;
					ev.preventDefault();
					ev.stopPropagation();
					if (options.onToggleAttempts) options.onToggleAttempts(n.cap, ev);
				});
				chip.addEventListener("click", (ev) => {
					ev.stopPropagation();
					if (options.onToggleAttempts) options.onToggleAttempts(n.cap, ev);
				});
				el.appendChild(chip);
				el.dataset.cap = n.cap;
			}

			// 不参与这次执行的底图节点（剪枝 / deadport）常亮：它们是"配置里有、
			// 这次没走"的底图，不该跟着回放一起浮现。
			if (!participates) el.classList.add("is-in");

			// 点卡片走 onNodeClick（跳任务详情）；重试明细只由角标触发，
			// 两者不叠加 —— 否则点卡片既跳转又弹层，弹层会盖住跳转。
			if (options.onNodeClick) {
				el.style.cursor = "pointer";
				wireNodeLink(el, n, (ev) => options.onNodeClick(n, ev), () => dragMoved);
				el.addEventListener("click", (ev) => {
					if (dragMoved) return;
					ev.stopPropagation();
					options.onNodeClick(n, ev);
				});
				clickable.push(el);
			}

			canvas.appendChild(el);
			nodeEls.set(n.id, { node: n, el: el, participates: participates });
		}
		rovingFocus(canvas, clickable);

		// ---- 边（契约 §5：4 层丝带 + 主 path） -----------------------------
		for (const e of edgeItems) {
			const gid = "slg-" + uid + "-" + e.i;
			const grad = svg("linearGradient", {
				id: gid,
				gradientUnits: "userSpaceOnUse",
				x1: "0",
				y1: "0",
				x2: "0",
				y2: "0",
			});
			const endColor = preview
				? silkPreviewColor(e.toNode.kind)
				: e.loopback
					? "var(--st-acked)"
					: silkStatusColor(e.toNode.kind);
			for (const [off, color, op] of [
				["0", "var(--accent)", ".22"],
				[".58", "var(--accent)", ".85"],
				["1", endColor, ".95"],
			]) {
				grad.appendChild(svg("stop", { offset: off, "stop-color": color, "stop-opacity": op }));
			}
			defs.appendChild(grad);

			const g = svg("g", { class: "sl-edge" });
			if (e.muted) g.classList.add("is-muted");
			if (e.loopback) {
				g.classList.add("is-loop");
				// 环上的边用"加深"而不是告警色（E2E 也按 is-hot 数环上的边）
				g.classList.add("is-hot");
			}

			const mkLayer = (cls) => {
				const p = svg("path", { class: cls, d: "" });
				// **stroke 必须走内联样式**：ui.css 有全局 `.flograph-svg path { stroke:
				// var(--line-strong) }`，CSS 声明稳压 presentation attribute，
				p.style.stroke = "url(#" + gid + ")";
				return p;
			};
			const under = mkLayer("sl-under");
			// 原来挂 SVG 高斯模糊（url(#sl-soft-uid)）：每条边一块大面积模糊重绘区，
			// 43 条边叠加时主线程掉帧。改成 CSS 里无 filter 的半透明宽描边，
			// 观感是更干净的辉光，但不需要 filter 合成层。
			const mid = mkLayer("sl-mid");
			const core = mkLayer("sl-core");
			core.dataset.from = e.from;
			core.dataset.to = e.to;
			core.dataset.port = e.port || "";
			core.dataset.tip =
				(e.fromNode.label || e.from) +
				" \u2192 " +
				(e.toNode.label || e.to) +
				(e.port ? " \u00b7 " + e.port : "") +
				(e.times > 1 ? " \u00d7" + e.times : "");
			const marker = "url(#" + arrowId + ")";
			core.setAttribute("marker-end", marker);
			// is-muted / is-pre 都要落在**主 path 上**（E2E 直接读主 path 的 class）
			if (e.muted) core.classList.add("is-muted");
			if (e.loopback) core.classList.add("is-hot");
			const shim = mkLayer("sl-shim");

			g.appendChild(under);
			g.appendChild(mid);
			g.appendChild(core);
			if (!e.muted) {
				// muted 边不生成 shim/bead：底图不需要"流动"，也省一批合成层。
				g.appendChild(shim);
				if (!reduceNow()) {
					const bead = svg("circle", { class: "sl-bead", r: e.loopback ? "2.8" : "2.6" });
					bead.style.display = "none";
					g.appendChild(bead);
					e.bead = bead;
				}
			}
			svgRoot.appendChild(g);

			e.g = g;
			e.grad = grad;
			e.marker = marker;
			e.core = core;
			e.layers = [under, mid, core, shim];
		}

		// ---- 边标签（契约 §5.5）：出口名 / 复走次数 -----------------------
		// 内容只有两种信息：
		//   · port：**只在预览里**画 —— 源详情页的 port 是拓扑推导过的
		//     "多出口历史数据"（graphs.js 的 showPort），是唯一能区分两条
		//     同起终点的信息。trace 页的 port 还背着事件类型（sourcePort），
		//     把它画到线上就和"走过几次"混成一种标签，且违反 hide-ports §4
		//     （出口名不上图）—— 所以那边继续不画。
		//   · ×N：这条边真的走了多次（重试/回环）。预览里 times=1，不会出现。
		// 宁缺不叠：放不下就不放（placeLabels 会避让）。
		for (const e of edgeItems) {
			const bits = [];
			if (preview && e.port) bits.push(e.port);
			if (e.times >= 2) bits.push("\u00d7" + e.times);
			if (!bits.length) continue;
			const lb = div("flograph-edge-label is-pre", bits.join(" "));
			lb.dataset.from = e.from;
			lb.dataset.to = e.to;
			canvas.appendChild(lb);
			e.label = lb;
		}

		// ---- loop badge（契约 §7）：每条回边一个 ---------------------------
		// 预览不画：徽章写的是「走了几次」（↺ ×N），而预览里每条边只描出
		// 一遍，「×1」只会在图上多出一堆没有信息量的标签。回边的弧形
		// 本身已经表达了「这条路会绕回来」。
		for (const e of edgeItems) {
			if (!e.loopback) continue;
			if (preview) continue;
			const b = div("loop-badge");
			const n = Math.max(1, e.times || 1);
			b.textContent = "\u21ba \u00d7" + n;
			b.title =
				"\u5faa\u73af\uff1a" +
				(e.fromNode.label || e.from) +
				" \u2192 " +
				(e.toNode.label || e.to) +
				"\uff0c\u8d70\u4e86 " +
				n +
				" \u6b21";
			canvas.appendChild(b);
			e.badge = b;
		}

		// ---- 布局（契约 §4）：紧凑分层 + 主父树 ----------------------------
		// 主父选择用**确定性**规则：按 spec 的边顺序，每个节点取第一条非回边入边。
		// 为什么不是契约 §4.1.3 字面的「优先 times>0」：在 t9 上那样选会得到
		// run-tests 挂在 analyze-pr、alert 挂在 report-send 的树，最深 4 列 / 3 行
		// （contentH 484 → 舞台 560px），既与 §4.3 记录的 t9 实测（2 行 / maxDepth 6
		// / 2576×376）不符，也直接撞上 §11 与 fit 断言的「纵向完整收进舞台」。
		// 详见交付报告「与契约的偏离」。
		function computeGrid() {
			const parent = new Map();
			for (const e of edgeItems) {
				if (e.loopback) continue;
				if (!e.from || e.from === ROOT_ID) continue; // 触发器独占第 0 列
				if (e.to === ROOT_ID) continue;
				if (parent.has(e.to)) continue;
				parent.set(e.to, e.from);
			}
			// 深度：沿 parent 链迭代求解（发现环就把环头当 root，绝不递归爆栈）
			const depth = new Map();
			for (const n of nodes) {
				if (n.id === ROOT_ID || depth.has(n.id)) continue;
				const chain = [];
				const seen = new Set();
				let cur = n.id;
				while (cur && !depth.has(cur) && !seen.has(cur)) {
					seen.add(cur);
					chain.push(cur);
					cur = parent.get(cur) || null;
				}
				let base = cur && depth.has(cur) ? depth.get(cur) : -1;
				for (let k = chain.length - 1; k >= 0; k--) {
					base = Math.max(0, base + 1);
					depth.set(chain[k], base);
				}
			}
			// 同一 depth 内的兄弟顺序：首次执行拍号 → id
			const kids = new Map();
			for (const n of nodes) {
				const p = parent.get(n.id);
				if (!p) continue;
				if (!kids.has(p)) kids.set(p, []);
				kids.get(p).push(n.id);
			}
			const kidIdx = new Map();
			for (const arr of kids.values()) {
				arr.sort((a, b) => execKey(a) - execKey(b) || String(a).localeCompare(String(b)));
				arr.forEach((id, i) => kidIdx.set(id, i));
			}
			let maxDepth = 0;
			const byDepth = new Map();
			for (const n of nodes) {
				if (n.id === ROOT_ID) continue;
				const d = depth.get(n.id) || 0;
				maxDepth = Math.max(maxDepth, d);
				if (!byDepth.has(d)) byDepth.set(d, []);
				byDepth.get(d).push(n.id);
			}
			/* 折列：同 depth 超 4 行就开子列。全量拓扑预览传 stackSiblings 关掉 ——
			 * 13 个同层兄弟折成 3 列会把树打散，后续层被推到更右、跨列边交叉。 */
			const MAXROWS_PER_COL = options.stackSiblings ? Infinity : 4;
			const rowOf = new Map();
			const subColOf = new Map();
			const taken = new Map();
			for (let d = 0; d <= maxDepth; d++) {
				const ids = (byDepth.get(d) || []).slice().sort((a, b) => {
					const pa = parent.get(a);
					const pb = parent.get(b);
					const ra = pa && rowOf.has(pa) ? rowOf.get(pa) : 0;
					const rb = pb && rowOf.has(pb) ? rowOf.get(pb) : 0;
					return (
						ra - rb ||
						(kidIdx.get(a) || 0) - (kidIdx.get(b) || 0) ||
						execKey(a) - execKey(b) ||
						String(a).localeCompare(String(b))
					);
				});
								const cols = Math.max(1, Math.ceil(ids.length / MAXROWS_PER_COL));
				const rowsPerCol = Math.ceil(ids.length / cols);
				ids.forEach((id, k) => {
					const subCol = Math.min(cols - 1, Math.floor(k / rowsPerCol));
					const base = k - subCol * rowsPerCol;
					const p = parent.get(id);
										const prefer = subCol === 0 && p && rowOf.has(p) ? rowOf.get(p) : base;
					const used = taken.get(d + ":" + subCol) || new Set();
					taken.set(d + ":" + subCol, used);
					let row = prefer;
					if (used.has(row)) {
						row = -1;
						for (let kk = 1; kk < 400 && row < 0; kk++) {
							if (prefer - kk >= 0 && !used.has(prefer - kk)) row = prefer - kk;
							else if (!used.has(prefer + kk)) row = prefer + kk;
						}
						if (row < 0) row = prefer;
					}
					used.add(row);
					rowOf.set(id, row);
					subColOf.set(id, subCol);
				});
			}
			let maxRow = 0;
			for (const r of rowOf.values()) maxRow = Math.max(maxRow, r);
			const roots = nodes.filter((n) => n.id !== ROOT_ID && !parent.has(n.id)).map((n) => n.id);
			return { parent: parent, depth: depth, row: rowOf, subCol: subColOf, maxDepth: maxDepth, maxRow: maxRow, roots: roots };
		}
		const G = computeGrid();

		let geo = null;
		let zoom = 1;
		let minZoom = 1;
		let userZoom = carryZoom ? carryZoom.userZoom === true : false;
		let liveFlow = false;

		/** 容器可用宽度（= 舞台可视宽）。用于纵向档按实宽收窄卡片列。 */
		function layoutWidth() {
			const w = scroll.clientWidth || container.clientWidth || 0;
			return w > 0 ? w : 910;
		}

		/**
		 * 坐标（契约 §4.4）。**两个轴向，同一张图**（#369）：
		 *
		 *   横向（≥820）  x 按列（depth）、y 按行（row），触发器独占第 0 列。
		 *   纵向（<820）  y 按列（depth）、x 按行（row），触发器占**顶部整行**。
		 *
		 * 纵向的唯一目的：390/360 下**不需要横滚就能读完一整条链**（单列卡片宽
		 * 只有 168，9 层链也放得下），而不是把图折叠成摘要。`inset` 在两个轴向
		 * 里含义不同：横向是顶部弧要占的 TOP，纵向是回边 lane 要占的侧边内距。
		 */
		function computeGeo(inset, vertical) {
			if (vertical) return computeGeoVertical(inset);
			const nm = isNarrow() ? SILK_CFG.mobile : SILK_CFG;
			const P = nm.PAD;
			let W = nm.W;
			const H = nm.H;
			const GX = nm.GX;
			const GY = nm.GY;
			let TRIGW = nm.TRIGW;
			const TOP = inset;
			/* 窄档按容器实宽收窄：手机 342px 装 6 个横排节点，固定 148px 宽的卡
			 * 排出来 874px，fit 只能缩到 0.29 —— 字读不出、下面空一大片、还提示
			 * 「可横向拖动」。收窄到 MINW 仍装不下才退回横向滚动。 */
			if (isNarrow()) {
				const cols = G.maxDepth + 1;
				const avail = layoutWidth() - P * 2;
				const trigW = trigger ? nm.TRIGW + GX : 0;
				const fitW = Math.floor((avail - trigW - (cols - 1) * GX) / cols);
				if (fitW < W) {
					const k = Math.max(nm.MINW, fitW) / W;
					W = Math.max(nm.MINW, fitW);
					TRIGW = Math.round(nm.TRIGW * k);
				}
			}
			// 触发器列只在**真有触发器节点**时占位。
			// 无底图的链路（首页只画执行链、或源已被删）里没有 __trigger__ 节点，
			// 无条件留 198+92px 会让整张图整体右移，左边空出一大片空白 —— 看上去
			// 像图没画完，还白占掉可视区 1/5 的宽度。
			const trigCol = trigger ? TRIGW + GX : 0;
			const GX_SUB = Math.round(GX * 0.1);
						const colsOfDepth = new Map();
			for (const n of nodes) {
				if (n.id === ROOT_ID) continue;
				const d = G.depth.get(n.id) || 0;
				const sc = G.subCol ? G.subCol.get(n.id) || 0 : 0;
				colsOfDepth.set(d, Math.max(colsOfDepth.get(d) || 1, sc + 1));
			}
						const xOfDepth = new Map();
			let accX = P + trigCol;
			for (let d = 0; d <= G.maxDepth; d++) {
				xOfDepth.set(d, accX);
				accX += (colsOfDepth.get(d) || 1) * (W + GX_SUB) - GX_SUB + GX;
			}
			const rowsOfCol = new Map();
			for (const n of nodes) {
				if (n.id === ROOT_ID) continue;
				const d = G.depth.get(n.id) || 0;
				const sc = G.subCol ? G.subCol.get(n.id) || 0 : 0;
				const key = d + ":" + sc;
				const r = G.row.get(n.id) || 0;
				const cur = rowsOfCol.get(key) || { min: r, max: r };
				cur.min = Math.min(cur.min, r);
				cur.max = Math.max(cur.max, r);
				rowsOfCol.set(key, cur);
			}
			let liveMin = Infinity, liveMax = -Infinity;
			for (const n of nodes) {
				if (n.id === ROOT_ID || n.pruned) continue;
				const r = G.row.get(n.id) || 0;
				liveMin = Math.min(liveMin, r);
				liveMax = Math.max(liveMax, r);
			}
			const hasLive = liveMin <= liveMax;
			const maxRowsAll = Math.max(1, G.maxRow + 1);
			const liveMid = hasLive ? (liveMin + liveMax) / 2 : (maxRowsAll - 1) / 2;
						const bandMid = (maxRowsAll - 1) / 2;
						let minOff = Infinity;
			for (const n of nodes) {
				if (n.id === ROOT_ID) continue;
				const d = G.depth.get(n.id) || 0;
				const sc = G.subCol ? G.subCol.get(n.id) || 0 : 0;
				const span = rowsOfCol.get(d + ":" + sc) || { min: 0, max: 0 };
				const colRows = span.max - span.min + 1;
				minOff = Math.min(minOff, (maxRowsAll - colRows) / 2 - span.min + (liveMid - bandMid));
			}
			if (!isFinite(minOff)) minOff = 0;
			for (const n of nodes) {
				if (n.id === ROOT_ID) continue;
				const d = G.depth.get(n.id) || 0;
				const r = G.row.get(n.id) || 0;
				const sc = G.subCol ? G.subCol.get(n.id) || 0 : 0;
				n.depth = d;
				n.row = r;
				n.subCol = sc;
				n.x = (xOfDepth.get(d) || 0) + sc * (W + GX_SUB);
								const span = rowsOfCol.get(d + ":" + sc) || { min: r, max: r };
				const colRows = span.max - span.min + 1;
				const off = (maxRowsAll - colRows) / 2 - span.min + (liveMid - bandMid);
				n.y = TOP + (r + off) * (H + GY);
				n.w = W;
				n.h = H;
			}
			const trigOff = (maxRowsAll - 1) / 2 - 0 + (liveMid - bandMid);
			let minY = Infinity;
			for (const n of nodes) if (n.id !== ROOT_ID) minY = Math.min(minY, n.y);
			const shift = isFinite(minY) ? TOP - minY : 0;
			for (const n of nodes) if (n.id !== ROOT_ID) n.y += shift;
			const rootRows = G.roots.map((id) => G.row.get(id) || 0);
			const trigRow = rootRows.length
				? rootRows.reduce((a, b) => a + b, 0) / rootRows.length
				: 0;
			if (trigger) {
				trigger.depth = -1;
				trigger.row = trigRow;
				trigger.x = P;
				trigger.w = TRIGW;
				trigger.h = H;
								trigger.y = TOP + (trigRow + trigOff) * (H + GY) + shift;
			}
						const lastX = xOfDepth.get(G.maxDepth) || 0;
			const lastCols = colsOfDepth.get(G.maxDepth) || 1;
			const GX_SUBW = Math.round(GX * 0.1);
			const contentW = lastX + lastCols * W + (lastCols - 1) * GX_SUBW + P;
			/* 顶部弧的 inset 只需要**上方**的空间。桌面从 #silk 起就一直按
			 * 「上下各留一份 TOP」写（TOP*2），在 78px 卡片下不算显眼；窄档卡片
			 * 58 高、TOP 又有 60~190（回边分道），下半边就空出一大块，看起来像
			 * 「图没画完」。窄档改成只留上方 TOP，下方回到基础内边距 14。
			 * 桌面保持原式，一个像素都不动。 */
				let maxBottom = 0;
			for (const n of nodes) {
				if (n.id === ROOT_ID) continue;
				maxBottom = Math.max(maxBottom, n.y + n.h);
			}
			if (trigger) maxBottom = Math.max(maxBottom, trigger.y + trigger.h);
			const contentH =
				Math.max(maxBottom, TOP + H) +
				(isNarrow() ? 44 : 14); /* 窄档底部 30px 给「← 可横向拖动 →」，别压在卡片上 */
			return {
				vertical: false,
				P: P,
				W: W,
				H: H,
				GX: GX,
				GY: GY,
				TRIGW: TRIGW,
				TOP: TOP,
				contentW: contentW,
				contentH: contentH,
			};
		}

		/**
		 * 纵向几何（手机档）：depth 向下、row 向右，触发器是顶部整行。
		 *
		 * 卡片宽度是**按容器实宽算出来的**，不是写死的：同一深度可能有多个兄弟
		 * （row > 0），列数多的时候只有把卡片等比收窄才能保证
		 * `contentW ≤ 容器宽` —— 那条才是「手机上看整张图不用横滚」的真判据。
		 * 收窄到 MINW 还不够时（同层 ≥3 个兄弟的扇出）才退回横向滚动，由
		 * pan-hint + 两端渐隐兑现"可拖"的可见提示 —— 这是兜底，不是默认路径。
		 */
		function computeGeoVertical(inset) {
			const cfg = isNarrow() ? SILK_CFG.mobile : SILK_CFG.deskV;
			const H = cfg.H;
			const GX = cfg.GX;
			const GY = cfg.GY;
			const cols = G.maxRow + 1;
			const availW = layoutWidth();
			const P = inset;
			const inner = Math.max(cfg.MINW, availW - inset * 2);
			/* 窄档每行**只放一个**节点：同 depth 的兄弟纵向排开，而不是并排。
			 * 原来 cols=maxRow+1 把宽度按兄弟数平分，手机 342px 两个兄弟就只剩
			 * 124px（MINW），卡片只占一半宽、名字被截成「anotify…」。
			 * 纵向滚动是天然的（下面还有 498px 高的舞台），不需要省高度。 */
			const oneCol = isNarrow();
			const effCols = oneCol ? 1 : cols;
			// 单列时允许吃满容器宽（MINW 只在多列平分时才需要兜底）
			const floorW = oneCol ? 0 : cfg.MINW;
			const fitW = Math.floor((inner - (effCols - 1) * GX) / effCols);
			const capW = oneCol ? Math.max(cfg.W, inner) : cfg.W;
			const W = Math.max(floorW, Math.min(capW, fitW));
			const innerW = effCols * W + (effCols - 1) * GX;
			// 触发器占**顶部整行**（横贯画布）；节点列在它下面居中
			const trigW = trigger ? Math.max(innerW, inner) : 0;
			const offX = P + Math.max(0, Math.floor((inner - innerW) / 2));
			const topOff = trigger ? H + GY : 0;
			/* 单列时每行只放一个节点：全局游标按 (depth, row) 顺序往下排，
			 * 否则相邻 depth 的累计量各算各的，record 会和 review 撞在同一 y。 */
			const single = nodes
				.filter((n) => n.id !== ROOT_ID)
				.slice()
				.sort((a, b) => {
					const da = G.depth.get(a.id) || 0, db = G.depth.get(b.id) || 0;
					return da - db || (G.row.get(a.id) || 0) - (G.row.get(b.id) || 0);
				});
			const slotOf = new Map();
			single.forEach((n, i) => slotOf.set(n.id, i));
			for (const n of nodes) {
				if (n.id === ROOT_ID) continue;
				const d = G.depth.get(n.id) || 0;
				const r = G.row.get(n.id) || 0;
				n.depth = d;
				n.row = r;
				if (oneCol) {
					n.x = offX;
					n.y = P + topOff + slotOf.get(n.id) * (H + GY);
				} else {
					n.x = offX + r * (W + GX);
					n.y = P + topOff + d * (H + GY);
				}
				n.w = W;
				n.h = H;
			}
			if (trigger) {
				trigger.depth = -1;
				trigger.row = 0;
				trigger.x = P;
				trigger.y = P;
				trigger.w = trigW;
				trigger.h = H;
			}
			/* 无 trigger 时（链路没有根事件，graphs.js 会不给 root）列是**在容器里
			 * 居中**的：offX = P + (inner-innerW)/2。此时画布宽必须也覆盖 inner，
			 * 否则 contentW 只算到 2P+innerW，卡片会跑出画布右边界、整张图在
			 * margin:auto 的画布上再右移一次（390 下单列链实测偏 ~97px）。 */
			const contentW = P * 2 + Math.max(innerW, trigW, trigger ? 0 : inner);
			const contentH = P * 2 + topOff + (G.maxDepth + 1) * H + G.maxDepth * GY;
			return {
				vertical: true,
				P: P,
				W: W,
				H: H,
				GX: GX,
				GY: GY,
				TRIGW: trigW,
				TOP: P,
				layoutW: availW,
				contentW: contentW,
				contentH: contentH,
			};
		}

		/** 碰撞检测：沿曲线采样，看是否落进**无关**节点矩形（内缩 1px，同 E2E）。 */
		function routeHitsNodes(route, fromId, toId) {
			for (let k = 1; k < 40; k++) {
				const p = silkCubicAt(route, k / 40);
				for (const n of nodes) {
					if (n.id === fromId || n.id === toId) continue;
					if (p.x > n.x + 1 && p.x < n.x + n.w - 1 && p.y > n.y + 1 && p.y < n.y + n.h - 1) {
						return true;
					}
				}
			}
			return false;
		}

		/**
		 * 路由选择：每条边按"候选顺序"取第一个**不穿过无关节点**的形状。
		 *
		 * 候选顺序 = 契约 §5 的三种路由（前向 / 行间带 / 顶部弧），第 3 种之前
		 * 插一条「同层跨列绕行」：同行、往前、中间隔着别的卡片时，§5.1 的 S 波
		 * 会横穿那些卡片（t9 的 analyze-pr→run-tests 与 report-send→alert 就是）。
		 * 顶部弧按需分道：只有真的走了顶部空隙的边才占一道，TOP 跟着道数长。
		 */
		function routeAll(g) {
			const routes = [];
			let lane = 0;
			for (const e of edgeItems) {
				const from = e.fromNode;
				const to = e.toNode;
				const rowDiff = Math.abs((to.row || 0) - (from.row || 0));
				const x1 = from.x + from.w;
				const y1 = from.y + from.h / 2;
				const x2 = to.x - 4;
				const y2 = to.y + to.h / 2;
				const forward = x2 - x1 >= 40 && rowDiff <= 1;
				const cands = [];
				if (g.vertical) {
					/* 纵向档（#369）：目标在下方 → 竖向 S 曲线（主方向）；
					 * 其余（回边 / 上行跳转 / 同层连线）→ 侧弧，左右各试一次，
					 * 先左后右（从左往右读，左侧 lane 是“回边跑道”）。 */
					if (to.y > from.y + from.h - 1) cands.push(silkVFlow(from, to, g.GY));
					cands.push(silkSideArc(from, to, lane, 1, SILK_CFG.mobile.LANE));
					cands.push(silkSideArc(from, to, lane, -1, SILK_CFG.mobile.LANE));
				} else if (e.loopback) {
					cands.push(silkTopArc(from, to, lane));
				} else {
					/* 相邻两卡之间先试短曲线（窄档与桌面都用）：让连线在两张卡
					 * 之间的空隙里走完，而不是绕到卡片上方。往右走右侧出→左侧入，
					 * 往左走左侧出→右侧入。 */
					/* 不看 rowDiff：兄弟竖排时 triage→implement-* 的 rowDiff 是 2~12，
					 * 但它们就在相邻列。限 rowDiff<=1 会让这 22 条边全落到顶部弧。 */
					if (x2 - x1 >= 8) cands.push(silkHFlow(from, to));
					/* 往左走：判据是「from 左边 − to 右边」的间隙，不是 x1−x2 ——
					 * 两卡上下叠着时 x1−x2 为正但实际没有左右间隙，会算出负 gap。 */
					if (from.x - (to.x + to.w) >= 8) cands.push(silkHFlowBack(from, to));
					if (to.y + to.h <= from.y && Math.min(from.x + from.w, to.x + to.w) - Math.max(from.x, to.x) > from.w * 0.5) {
						cands.push(silkColUp(from, to, lane, -1, 14));
						cands.push(silkColUp(from, to, lane, 1, 14));
					}
					if (forward) cands.push(silkBezierRoute(x1, y1, x2, y2));
					if (rowDiff === 1) cands.push(silkBandRoute(from, to, g.GY));
					// 同层跨列：优先走顶部弧（lab 的形态），长横带只做
					// 顶部被占满时的 fallback；TOP 会随 lane 数增长。
					if (rowDiff === 0 && e.from !== ROOT_ID) {
						cands.push(silkTopArc(from, to, lane));
					}
					if (rowDiff === 0) cands.push(silkRowBandRoute(from, to, G.maxRow, g.GY));
					cands.push(silkTopArc(from, to, lane));
				}
				let chosen = cands[0];
				for (const c of cands) {
					if (c && !routeHitsNodes(c, e.from, e.to)) {
						chosen = c;
						break;
					}
				}
				/* lane 分道：横向是顶部弧分道（TOP 跟着长），纵向是侧弧分道。
				 * muted 的边**不占独立道**：展开未执行分支时 20 条各占一道会把 TOP
				 * 顶到 468px（88 + 19×20），整张图被压到下半屏。底图连线是示意，
				 * 共用一道即可。 */
				if (chosen && (chosen.kind === "top" || chosen.kind === "side") && !e.muted) lane += 1;
				routes.push(chosen);
			}
			return { routes: routes, lanes: lane };
		}

		let baseH = 480;

		function measureBaseHeight() {
			const prev = container.style.getPropertyValue("--silk-h");
			if (prev) container.style.removeProperty("--silk-h");
			const h = container.getBoundingClientRect().height || 480;
			if (prev) container.style.setProperty("--silk-h", prev);
			return h;
		}

		/**
		 * 舞台高度收敛（契约 §9）：先量旧的 clamp 值，再取 min(需要的高度, 旧值)。
		 * 图比舞台矮就不留白（silk 的舞台永远是"刚好装下这张图"），
		 * 比舞台高就保持原高度、由滚动条兜底。
		 *
		 * 外壳高度（bar + hud + 上下边框）必须**实测**，不能写死 39 + 35：
		 * 断点改高度时（#382 手机端把 bar 拆两行、hud 抬到 50px 给 44px 控件
		 * 让位），写死值会让舞台少算几十像素 —— 图在卡片里冒出纵向滚动条，
		 * 而"图完整可见"是 silk 的硬约束。实测值对这种改动天然免疫。
		 */
		function chromeHeight() {
			return (bar.offsetHeight || 39) + (hud.offsetHeight || 35) + 2;
		}

		function updateStageHeight() {
			if (!geo) return;
			const need = Math.round(geo.contentH + chromeHeight());
			const cur = container.style.getPropertyValue("--silk-h");
			/* 纵向档（#369 用户裁决：“不能为了手机牺牲视觉效果”）：
			 * 舞台高度 = 内容高度，**不夹到 560** —— 手机上整张图一屏装不下就由
			 * **页面**滚动，卡内不再套一层纵向滚动（嵌套滚动会吃掉滚轮/手势，
			 * 也让“这是一张图”变成“一个滚动框”）。全屏态例外：那里本来就该
			 * 用内部滚动看超大图（没有页面可滚）。 */
			/* 窄档横向（用户裁决：手机上也要横向）：舞台只包住内容，
			 * 下面不留一大片空白 —— 一张 58px 高的卡片配 327px 的舞台，
			 * 看起来像"图没加载完"。 */
			if (isNarrow() && !container.classList.contains("is-fullscreen")) {
				if (cur !== need + "px") container.style.setProperty("--silk-h", need + "px");
				return;
			}
			if (geo.vertical && !container.classList.contains("is-fullscreen")) {
				if (cur !== need + "px") container.style.setProperty("--silk-h", need + "px");
				return;
			}
			// 顶部弧会让内容比旧舞台高；允许舞台跟着长到 560，
			// 否则 480 卡片里会出现 12px 纵向滚动条（E2E 纵向完整断言）。
			const want = Math.round(Math.min(need, Math.max(baseH, 560)));
			if (cur !== want + "px") container.style.setProperty("--silk-h", want + "px");
		}

		/**
		 * 缩放只走 transform，盒子保持原尺寸：原来既把 width 乘 zoom 又叠
		 * scale(zoom)，zoom=0.6 时 2178px 内容只占 784px、右侧被裁，fit 完仍装不下。
		 * 可滚范围交给 sizer 撑。 */
		function applyZoom() {
			if (!geo) return;
			canvas.style.width = Math.round(geo.contentW) + "px";
			canvas.style.height = Math.round(geo.contentH) + "px";
			if (zoom === 1) {
				canvas.style.transform = "";
				canvas.style.transformOrigin = "";
			} else {
				canvas.style.transformOrigin = "0 0";
				canvas.style.transform = "scale(" + zoom + ")";
			}
						const sizer = container.querySelector(".flograph-sizer");
			if (sizer) {
				sizer.style.width = Math.round(geo.contentW * zoom) + "px";
				sizer.style.height = Math.round(geo.contentH * zoom) + "px";
			}
			/* 缩放会改变内容宽：提示的“可横向拖动”是否成立要重新量（IDX-3） */
			syncOverflow();
		}

		function overlap2(a, b, pad) {
			const p = pad || 0;
			return a.l < b.r + p && a.r > b.l - p && a.t < b.b + p && a.b > b.t - p;
		}

		/** ×N 标签落点（契约 §5.5）：中点为先，按固定序列避让；全撞就跳过。 */
		function placeLabels() {
			const nodeRects = nodes.map((n) => ({ l: n.x, r: n.x + n.w, t: n.y, b: n.y + n.h }));
			const badgeRects = [];
			for (const e of edgeItems) {
				if (!e.badge) continue;
				const w = e.badge.offsetWidth || 44;
				const h = e.badge.offsetHeight || 18;
				badgeRects.push({
					l: e.badgeCx - w / 2,
					r: e.badgeCx + w / 2,
					t: e.badgeCy - h / 2,
					b: e.badgeCy + h / 2,
				});
			}
			const placed = [];
			const cands = [0.5, 0.58, 0.42, 0.66, 0.34, 0.74, 0.26, 0.82, 0.18];
			for (const e of edgeItems) {
				if (!e.label) continue;
				const path = e.core;
				const len = path.getTotalLength ? path.getTotalLength() : 0;
				const w = e.label.offsetWidth || 40;
				const h = e.label.offsetHeight || 16;
				let spot = null;
				for (const t of cands) {
					if (!len) break;
					const pt = path.getPointAtLength(len * t);
					const rc = { l: pt.x - w / 2, r: pt.x + w / 2, t: pt.y - h / 2, b: pt.y + h / 2 };
					if (nodeRects.some((r) => overlap2(rc, r, 2))) continue;
					if (placed.some((r) => overlap2(rc, r, 2))) continue;
					if (badgeRects.some((r) => overlap2(rc, r, 2))) continue;
					spot = { x: pt.x, y: pt.y, rc: rc };
					break;
				}
				if (!spot) {
					e.label.style.display = "none";
					continue;
				}
				e.label.style.display = "";
				e.label.style.left = spot.x + "px";
				e.label.style.top = spot.y + "px";
				placed.push(spot.rc);
			}
		}

		function placeBadges() {
			for (const e of edgeItems) {
				if (!e.badge || !e.route) continue;
				const r = e.route;
				let cx = (r.x1 + r.x2) / 2;
				let cy = Math.min(r.y1, r.y2) - 12;
				if (r.kind === "top") {
					cy = Math.min(r.c1y, r.c2y);
				} else if (r.kind === "vflow") {
					/* 纵向前向边：徽章放两卡之间空隙的**中线**，否则默认的
					 * min(y1,y2)-12 会正好压在源卡的副标题上。 */
					cx = r.x1;
					cy = (r.y1 + r.y2) / 2;
				} else if (r.kind === "side") {
					/* 侧弧的 lane 只有十几像素宽，徽章比 lane 宽 —— 钉在 lane 中段高度、
					 * 横向夹进画布内（往侧面挪一点），不压卡片正文。 */
					cx = r.c1x;
					cy = (r.y1 + r.y2) / 2;
					const half = (e.badge.offsetWidth || 44) / 2;
					cx = Math.max(half + 2, Math.min(geo.contentW - half - 2, cx));
				}
				e.badgeCx = cx;
				e.badgeCy = cy;
				e.badge.style.left = cx + "px";
				e.badge.style.top = cy + "px";
			}
		}

		/** 箭头 marker 跟着轴向收小：纵向档卡片小、线也细（stroke-width 1.15）。 */
		function applyEdgeScale(vertical) {
			/* 窄档的卡片尺寸/字号/线宽由 CSS 的 .is-narrow 段给（原先叫
			 * .is-vertical，纵向布局退役后改名，但小卡片那套数值继续生效）。 */
			container.classList.toggle("is-narrow", isNarrow());
			arrowMarker.setAttribute("markerWidth", vertical ? "10" : "11");
			arrowMarker.setAttribute("markerHeight", vertical ? "10" : "11");
			arrowMarker.setAttribute("refX", vertical ? "6.6" : "7");
			container.classList.toggle("is-vertical", vertical);
		}

		function applyGeometry() {
			const g = geo;
			applyEdgeScale(g.vertical);
			svgRoot.setAttribute("width", String(g.contentW));
			svgRoot.setAttribute("height", String(g.contentH));
			svgRoot.setAttribute("viewBox", "0 0 " + g.contentW + " " + g.contentH);
			// 1:1 用户单位：viewBox 与 CSS px 尺寸必须一致，否则线会被二次缩放。
			svgRoot.style.width = g.contentW + "px";
			svgRoot.style.height = g.contentH + "px";
			applyZoom();
			for (const n of nodes) {
				const rec = nodeEls.get(n.id);
				if (!rec) continue;
				rec.el.style.left = n.x + "px";
				rec.el.style.top = n.y + "px";
				rec.el.style.width = n.w + "px";
				rec.el.style.height = n.h + "px";
			}
			for (const e of edgeItems) {
				const r = e.route;
				if (!r) continue;
				for (const p of e.layers) p.setAttribute("d", r.d);
				// 渐变跟着端点走（userSpaceOnUse）：重排/断点切换后颜色方向不能歪。
				e.grad.setAttribute("x1", String(r.x1));
				e.grad.setAttribute("y1", String(r.y1));
				e.grad.setAttribute("x2", String(r.x2));
				e.grad.setAttribute("y2", String(r.y2));
				if (e.bead) e.bead.__d = r.d;
			}
			placeBadges();
			placeLabels();
			updateStageHeight();
		}

		function relayout() {
			const vertical = isVertical();
			/* 起手 inset：
			 *   横向 = 顶部弧要占的 TOP（有回边先给 88，没有 34）；
			 *   纵向 = 侧弧要占的侧边内距（无回边就是基础内边距）。
			 * 路由完再按“真的占了几道”收敛，最多迭代 3 次。 */
			const narrowHz = isNarrow();
			let inset = vertical
				? SILK_CFG.mobile.SIDE
				: edgeItems.some((e) => e.loopback)
					? (narrowHz ? 62 : 88)
					: (narrowHz ? 26 : 34);
			let routes = null;
			for (let iter = 0; iter < 3; iter++) {
				geo = computeGeo(inset, vertical);
				const res = routeAll(geo);
				routes = res.routes;
				/* 窄档（手机横向）把回边跑道的进深压紧：卡片只有 58 高，
				 * 桌面那套 88 + 20/道 会顶出 190px 的空白，卡片被挤到画面最下沿。
				 * 62 + 14/道 + 上限 104 —— 弧仍分得开，但不喧宾夺主。 */
				const next = vertical
					? res.lanes === 0
						? SILK_CFG.mobile.SIDE
						: SILK_CFG.mobile.SIDE + res.lanes * SILK_CFG.mobile.LANE
					: narrowHz
						? Math.min(104, res.lanes === 0 ? 26 : 62 + (res.lanes - 1) * 14)
						: res.lanes === 0
							? 34
							: 88 + (res.lanes - 1) * 20;
				if (next === inset) break;
				inset = next;
			}
			edgeItems.forEach((e, i) => {
				e.route = routes[i] || null;
			});
			applyGeometry();
		}

		baseH = measureBaseHeight();
		relayout();

				if (carryZoom && carryZoom.zoom > 0) {
			minZoom = computeMinZoom();
			zoom = Math.max(minZoom, Math.min(3, carryZoom.zoom));
			applyZoom();
		}

		function playFlip() {
			if (!prevSnap || !prevSnap.size) return;
			if (reduceNow()) return;
			const DUR = 620;
			const EASE = "cubic-bezier(.22,1,.36,1)";
			let animated = 0;
			for (const [id, rec] of nodeEls) {
				const el = rec && rec.el ? rec.el : rec;
				if (!el || !el.getBoundingClientRect) continue;
				const cap = el.dataset.cap;
				if (!cap) continue;
				const prev = prevSnap.get(cap);
				if (!prev || !prev.rects.length) continue;
												const wasOpen = prev.expanded;
				const nowOpen = el.classList.contains("is-expanded");
				const from = wasOpen === nowOpen
					? prev.rects[0]
					: wasOpen
						? prev.rects[0]
						: prev.rects[0];
				const now = el.getBoundingClientRect();
				const dx = from.left - now.left;
				const dy = from.top - now.top;
				if (Math.abs(dx) < 1 && Math.abs(dy) < 1) continue;
				const sc = Math.max(0.4, Math.min(1, from.width / (now.width || 1)));
				el.animate(
					[
						{ transform: `translate(${dx}px, ${dy}px) scale(${sc})`, opacity: wasOpen === nowOpen ? 1 : 0.35 },
						{ transform: "translate(0, 0) scale(1)", opacity: 1 },
					],
					{ duration: DUR, easing: EASE, fill: "both" },
				);
				animated++;
			}
						for (const e of edgeItems) {
				if (!e.g || !e.g.animate) continue;
				e.g.animate([{ opacity: 0 }, { opacity: 1 }], { duration: DUR * 0.8, easing: EASE, delay: DUR * 0.2 });
				animated++;
			}
			const sizerEl = container.querySelector(".flograph-sizer");
			if (sizerEl && prevSnap.canvasW) {
				const toW = sizerEl.getBoundingClientRect().width;
				if (Math.abs(toW - prevSnap.canvasW) > 4) {
					sizerEl.animate(
						[{ width: prevSnap.canvasW + "px" }, { width: toW + "px" }],
						{ duration: DUR, easing: EASE },
					);
				}
			}
			if (animated) container.classList.add("is-flipping");
			setTimeout(() => container.classList.remove("is-flipping"), DUR + 60);
		}
		if (prevSnap) requestAnimationFrame(playFlip);

		// ---- HUD 初值 ------------------------------------------------------
		/**
		 * 进度条 + 时钟，每 40ms 调一次，两处都不能触发布局：进度条用
		 * transform: scaleX（不用 width）；时钟只在内容变了才写 textContent
		 * （原来每 tick 都写，3 秒 79 次 layout）。 */
		let lastClockText = "";
		let lastClockKey = -1;
		function setProgress(sec) {
			const p = totalSec > 0 ? Math.max(0, Math.min(1, sec / totalSec)) : 0;
			hudFill.style.transform = "scaleX(" + p.toFixed(4) + ")";
			const shown = Math.min(sec, totalSec);
						const key = Math.round(shown * 10);
			if (key === lastClockKey) return;
			lastClockKey = key;
			const txt =
				silkFill(tt("graph.silk_clock", "\u56de\u653e {t}"), { t: silkFmtClock(shown) }) +
				" / " +
				silkFmtClock(totalSec);
			if (txt !== lastClockText) {
				lastClockText = txt;
				hudClock.textContent = txt;
			}
		}
		const doneLabel = () => outcome.done;
		setProgress(0);
		hudActive.textContent = tt("graph.silk_ready", "\u51c6\u5907\u56de\u653e");

		// ---- 相机（原生滚动，不用 transform） -----------------------------
		let followOff = false;
		/**
		 * 纵向档没有可横滚的画布（contentW ≤ 容器宽），"跟随当前节点"只能落到
		 * **页面**滚动上。只在用户亲手点重播/换速度时跟（playEnter(true)）：
		 * 挂载即播的那一次如果也跟，页面会在用户还在读标题时自己往下跳。
		 */
		let followWindow = false;
		/**
		 * 相机跟随默认**关**：挂载即播那次跟的话，读者还在看标题时视口就自己滑走；
		 * 视图固定在 fit 位置，节点自己逐个点亮。点「重播」才恢复跟随。 */
		let autoFollow = options.follow === true;
		function followTo(node) {
			if (!autoFollow || followOff || !node || node.id === ROOT_ID) return;
			if (geo && geo.vertical) {
				if (!followWindow) return;
				const rec = nodeEls.get(node.id);
				if (rec && rec.el.scrollIntoView) {
					rec.el.scrollIntoView({
						block: "nearest",
						inline: "nearest",
						behavior: reduceNow() ? "auto" : "smooth",
					});
				}
				return;
			}
			const max = Math.max(0, scroll.scrollWidth - scroll.clientWidth);
			// 预览在屏内不动、出屏才跟过去；trace 居中跟随。
			if (preview) {
				const pad = 18;
				const left = node.x - pad;
				const right = node.x + node.w + pad;
				const viewLeft = scroll.scrollLeft;
				const viewRight = viewLeft + scroll.clientWidth;
				let target = null;
				if (left < viewLeft) target = left;
				else if (right > viewRight) target = right - scroll.clientWidth;
				if (target == null) return;
				scroll.scrollTo({
					left: Math.max(0, Math.min(max, target)),
					top: scroll.scrollTop,
					behavior: reduceNow() ? "auto" : "smooth",
				});
				return;
			}
			scroll.scrollTo({
				left: Math.max(0, Math.min(max, node.x + node.w / 2 - scroll.clientWidth / 2)),
				top: scroll.scrollTop,
				behavior: reduceNow() ? "auto" : "smooth",
			});
		}
		function resetCamera() {
			followOff = false;
			scroll.scrollLeft = 0;
		}
		/**
		 * 预览播完回到起点：
		 *
		 * 源详情页的卡片比 trace 窄，而配置图往往比视口宽 —— 跟着流量一路
		 * 滑到最右后，留在屏幕上的是"尾巴"，读者反而看不到源在哪里。
		 * 预览是一次**从头讲到尾**的阅读，讲完应该回到开头（回放/重看从
		 * 起点开始），而不是把最后一张卡居中。用户自己拖过（followOff）
		 * 就不抢他的滚动位置。
		 */
		function backToStart() {
			if (followOff || scroll.scrollLeft === 0) return;
			scroll.scrollTo({ left: 0, top: scroll.scrollTop, behavior: reduceNow() ? "auto" : "smooth" });
		}

		function onScrollKey(ev) {
			const k = ev.key;
			if (k !== "ArrowRight" && k !== "ArrowLeft" && k !== "Home" && k !== "End") return;
			ev.preventDefault();
			followOff = true;
			const behavior = reduceNow() ? "auto" : "smooth";
			if (k === "Home") scroll.scrollTo({ left: 0, behavior: behavior });
			else if (k === "End") scroll.scrollTo({ left: scroll.scrollWidth, behavior: behavior });
			else scroll.scrollBy({ left: k === "ArrowRight" ? 140 : -140, behavior: behavior });
		}

		function onPointerDown(ev) {
			followOff = true;
			dragMoved = false;
			if (ev.pointerType !== "mouse" || ev.button !== 0) return;
			const startX = ev.clientX;
			const startY = ev.clientY;
			const startLeft = scroll.scrollLeft;
			const move = (e2) => {
				if (e2.pointerId !== ev.pointerId) return;
				const dx = e2.clientX - startX;
				if (!dragMoved) {
					if (Math.abs(dx) <= 3 && Math.abs(e2.clientY - startY) <= 3) return;
					dragMoved = true;
					scroll.classList.add("is-dragging");
					// Capture only a real drag: capturing down retargets a native
					// node click to scroll even when the pointer never moved.
					try { scroll.setPointerCapture?.(ev.pointerId); } catch (err) { /* unsupported / released */ }
				}
				scroll.scrollLeft = startLeft - dx;
			};
			const up = (e2) => {
				if (e2.pointerId !== ev.pointerId) return;
				scroll.classList.remove("is-dragging");
				window.removeEventListener("pointermove", move);
				window.removeEventListener("pointerup", up);
				window.removeEventListener("pointercancel", up);
				if (scroll.hasPointerCapture?.(ev.pointerId)) scroll.releasePointerCapture(ev.pointerId);
			};
			// Observe release even if an uncaptured pointer leaves the graph.
			window.addEventListener("pointermove", move);
			window.addEventListener("pointerup", up);
			window.addEventListener("pointercancel", up);
			ev.preventDefault();
		}
		const onStopFollow = () => {
			followOff = true;
		};

		function onWheel(ev) {
			const isPinch = ev.ctrlKey || ev.metaKey;
			const isMouseWheel = ev.deltaMode === 1 || Math.abs(ev.deltaY) >= 120;
			if (!isPinch && !isMouseWheel) return; // 触控板平移：交给原生滚动
			ev.preventDefault();
			followOff = true;
			userZoom = true;
						const k = Math.exp(-ev.deltaY * (isPinch ? 0.01 : 0.0022));
			const box = scroll.getBoundingClientRect();
			const px = ev.clientX - box.left;
			const py = ev.clientY - box.top;
						const innerX = (scroll.scrollLeft + px) / zoom;
			const innerY = (scroll.scrollTop + py) / zoom;
			const next = Math.max(minZoom, Math.min(3, zoom * k));
			if (Math.abs(next - zoom) < 0.0005) return;
			zoom = next;
			applyZoom();
						scroll.scrollLeft = Math.max(0, innerX * zoom - px);
			scroll.scrollTop = Math.max(0, innerY * zoom - py);
		}

		scroll.addEventListener("pointerdown", onPointerDown, { passive: false });
		scroll.addEventListener("wheel", onWheel, { passive: false });
		scroll.addEventListener("wheel", onStopFollow, { passive: true });
		scroll.addEventListener("touchstart", onStopFollow, { passive: true });
		scroll.addEventListener("keydown", onScrollKey);

		// ---- 控件（契约 §9）：speed / replay / zoom / fit / fullscreen -----
		const canReplay = replaySteps(beats, ROOT_ID, nodes) >= 2;
		const SPEEDS = [1, 0.5, 2];
		function paintSpeed(btn) {
			const txt = (revealSpeed === 1 ? "1" : String(revealSpeed)) + "\u00d7";
			btn.textContent = txt;
			const title = tt("graph.speed", "\u64ad\u653e\u901f\u5ea6") + " " + txt;
			btn.title = title;
			btn.setAttribute("aria-label", title);
		}
		if (canReplay) {
			const speedBtn = document.createElement("button");
			speedBtn.type = "button";
			speedBtn.dataset.fgAction = "speed";
			speedBtn.classList.add("fg-speed");
			paintSpeed(speedBtn);
			speedBtn.addEventListener("click", (ev) => {
				ev.stopPropagation();
				const i = SPEEDS.indexOf(revealSpeed);
				revealSpeed = SPEEDS[(i + 1) % SPEEDS.length] || 1;
				paintSpeed(speedBtn);
				playEnter(true);
			});
			ctrl.appendChild(speedBtn);
		}
		for (const [key, icon, title, fn] of [
			["replay", "replay", tt("graph.replay", "\u91cd\u64ad\u52a8\u753b"), () => playEnter(true)],
			["zoom-in", "zoom-in", tt("graph.zoom_in", "\u653e\u5927"), () => zoomBy(1.25)],
			["zoom-out", "zoom-out", tt("graph.zoom_out", "\u7f29\u5c0f"), () => zoomBy(1 / 1.25)],
			["fit", "fit", tt("graph.fit", "\u9002\u5e94\u89c6\u56fe"), () => fit(false, true)],
			["fullscreen", "expand", tt("graph.fullscreen", "\u5168\u5c4f"), () => toggleFullscreen()],
		]) {
			if (!canReplay && key === "replay") continue;
			if (key === "fullscreen" && !options.showFullscreen) continue;
			const b = document.createElement("button");
			b.type = "button";
			b.title = title;
			b.dataset.fgAction = key;
			b.setAttribute("aria-label", title);
			b.appendChild(ctrlIcon(icon));
			b.addEventListener("click", (ev) => {
				ev.stopPropagation();
				fn();
			});
			ctrl.appendChild(b);
		}

		function zoomBy(factor) {
			const next = Math.max(minZoom, Math.min(3, zoom * factor));
			if (Math.abs(next - zoom) < 0.001) return;
			userZoom = true;
			zoom = next;
			applyZoom();
		}
		function walkedBox() {
			let l = Infinity, t = Infinity, r = -Infinity, b = -Infinity;
			let n = 0;
			for (const [id, rec] of nodeEls) {
				const el = rec && rec.el ? rec.el : rec;
				if (!el || !el.classList) continue;
				if (el.classList.contains("is-pruned")) continue;
				if (rec && rec.participates === false) continue;
				const x = parseFloat(el.style.left) || 0;
				const y = parseFloat(el.style.top) || 0;
				const w = parseFloat(el.style.width) || el.offsetWidth || 238;
				const h = parseFloat(el.style.height) || el.offsetHeight || 78;
				l = Math.min(l, x); t = Math.min(t, y);
				r = Math.max(r, x + w); b = Math.max(b, y + h);
				n++;
			}
			if (!n || !isFinite(l)) return null;
			return { l, t, r, b, w: r - l, h: b - t };
		}
		function computeMinZoom(box) {
			const view = scroll.getBoundingClientRect();
			if (!view.width || !view.height) return 1;
			const target = box || { w: geo.contentW, h: geo.contentH };
			/* 留白跟布局档位走：硬编码 48 在桌面 1110px 上只是 9%，在手机 348px
			 * 容器上两侧共 96px（28% 的宽度）—— 图永远铺不满，右边空一截。 */
			const pad = isNarrow() ? SILK_CFG.mobile.PAD : 34;
			const sw = (view.width - pad * 2) / target.w;
			const sh = (view.height - pad * 2) / target.h;
			/* 内容远高于视口时只按宽度 fit：按高度算 zoom 会压到 0.41、字读不出。 */
			if (sh < sw && target.h > view.height * 1.6) return Math.max(0.2, Math.min(1, sw));
			return Math.max(0.2, Math.min(1, Math.min(sw, sh)));
		}
		function fit(all, force) {
			if (force) userZoom = false;
			const box = all ? null : walkedBox();
			const from = zoom;
			minZoom = computeMinZoom(box);
			zoom = minZoom;
			applyZoom();
			resetCamera();
			const sl = box ? Math.max(0, box.l * zoom - 48) : 0;
			/* 纵向滚到内容中间：主链（row 0）在中间，滚到顶部主链全在视口外（实测 4/17 可见）。 */
			scroll.scrollLeft = sl;
			/* 滚到内容中间（主链 row 0 在中间）。必须等 sizer 稳定后再写：入场动画
			 * 刚挂 is-growing 时 sizer 还按未点亮布局算，写进去会被浏览器按新尺寸
			 * 推走（实测 366 → 732，triage 被推到视口外 -47）。 */
			const midY = (geo.contentH * zoom - scroll.clientHeight) / 2;
			const wantTop = Math.max(0, midY);
			scroll.scrollTop = wantTop;
			requestAnimationFrame(() => {
				if (!container.isConnected || userZoom) return;
				scroll.scrollTop = wantTop;
			});
			/* 缩放变化本身也走过渡，否则 fit 是一次硬跳变，和 FLIP 不连贯。
			 * 关键帧终点必须是内联的 scale(zoom)：WAAPI 的动画值会**覆盖**内联
			 * 样式，写成 scale(1) 会让画面先放大到 k 倍再跳回 zoom（实测起点
			 * 1.2475、终点 0.595，中间一段比两边都大）。 */
			if (Math.abs(from - zoom) > 0.01 && !reduceNow()) {
				canvas.animate(
					[
						{ transform: `scale(${from})`, transformOrigin: "0 0" },
						{ transform: `scale(${zoom})`, transformOrigin: "0 0" },
					],
					{ duration: 520, easing: "cubic-bezier(.22,1,.36,1)" },
				);
			}
		}

		// ---- 伪全屏（与既有 FlowGraph 同一套做法） -------------------------
		const fsPlaceholder = document.createElement("div");
		fsPlaceholder.className = "flograph-placeholder";
		fsPlaceholder.hidden = true;
		let fullscreen = false;
		let fsRestore = null;

		function onFullscreenChange(v) {
			const b = ctrl.querySelector('[data-fg-action="fullscreen"]');
			if (b) {
				const title = v
					? tt("graph.exit_fullscreen", "\u9000\u51fa\u5168\u5c4f\uff08Esc\uff09")
					: tt("graph.fullscreen", "\u5168\u5c4f");
				b.title = title;
				b.setAttribute("aria-label", title);
				b.replaceChildren(ctrlIcon(v ? "collapse" : "expand"));
				b.classList.toggle("is-on", v);
			}
			fsHint.classList.toggle("is-on", v);
		}

		function setFullscreen(on) {
			if (on === fullscreen) return;
			fullscreen = on;
			if (on) {
				const box = container.getBoundingClientRect();
				fsRestore = {
					parent: container.parentNode,
					next: container.nextSibling,
					style: container.getAttribute("style"),
					w: Math.round(box.width),
					h: Math.round(box.height),
				};
				fsPlaceholder.style.width = fsRestore.w + "px";
				fsPlaceholder.style.height = fsRestore.h + "px";
				fsPlaceholder.hidden = false;
				if (container.parentNode) container.parentNode.insertBefore(fsPlaceholder, container);
				container.classList.add("is-fullscreen");
				document.body.appendChild(container);
				document.documentElement.classList.add("flograph-fullscreen-open");
			} else {
				document.documentElement.classList.remove("flograph-fullscreen-open");
				container.classList.remove("is-fullscreen");
				const r = fsRestore;
				if (r && r.parent) {
					if (r.next && r.next.parentNode === r.parent) r.parent.insertBefore(container, r.next);
					else r.parent.appendChild(container);
				}
				if (r && r.style == null) container.removeAttribute("style");
				else if (r) container.setAttribute("style", r.style);
				fsPlaceholder.remove();
				fsPlaceholder.hidden = true;
				fsRestore = null;
			}
			// 容器尺寸彻底变了：下一帧重排（含轴向断点与 --silk-h）
			requestAnimationFrame(() => {
				if (!fullscreen && !container.isConnected) return;
				baseH = measureBaseHeight();
				relayout();
				onFullscreenChange(fullscreen);
			});
		}
		function toggleFullscreen() {
			setFullscreen(!fullscreen);
		}
		function onFsKey(ev) {
			if (!fullscreen) return;
			if (ev.key === "Escape") {
				ev.preventDefault();
				setFullscreen(false);
			}
		}
		window.addEventListener("keydown", onFsKey);

		// ---- 尺寸变化：轴向变了 / 纵向列宽变了才重排（避免抖动），高度总是跟着重算 ----
		let ro = null;
		let rafResize = 0;
		function onResize() {
			if (rafResize) return;
			rafResize = requestAnimationFrame(() => {
				rafResize = 0;
				if (!container.isConnected) return;
				baseH = measureBaseHeight();
				const vertical = isVertical();
				/* 纵向档的卡片宽是按容器实宽算的（见 computeGeoVertical），所以
				 * 容器变窄/变宽也要重排，不只是轴向跳变。横向档的几何与容器宽无关。 */
				const widthDrift = vertical && Math.abs(layoutWidth() - (geo.layoutW || 0)) > 2;
				if (vertical !== geo.vertical || widthDrift) relayout();
				else updateStageHeight();
				syncOverflow();
			});
		}
		if (typeof ResizeObserver === "function") {
			ro = new ResizeObserver(onResize);
			ro.observe(scroll);
		}
		window.addEventListener("resize", onResize);

		// ---- 动画 / 状态机（契约 §8） -------------------------------------
		let animated = false;
		let lastStepMs = 0;
		let ticker = null;
		const timers = new Set();

		function clearTimers() {
			for (const id of Array.from(timers)) clearTimeout(id);
			timers.clear();
			if (ticker) {
				clearInterval(ticker);
				ticker = null;
			}
		}
		function later(fn, ms) {
			const id = setTimeout(() => {
				timers.delete(id);
				fn();
			}, ms);
			timers.add(id);
			return id;
		}

		/**
		 * 主线画完后的**无缝循环**流光：shim 每次位移一个 dash 周期，
		 * bead 同步循环；终点相位与起点一致，不会跳到中间。
		 */
		/**
		 * 流光（canvas 版）—— 零 SVG 重绘。
		 *
		 * 历程（2.5 秒 tracing raster）：
		 *   461ms  strokeDashoffset + SMIL animateMotion
		 *   367ms  去掉 bead drop-shadow + .sl-under 内联 SVG 模糊
		 *   132ms  shim 改 transform、bead 改 HTML 合成层
		 *     0ms  全部搬到 <canvas>（本实现）
		 *
		 * 根因：SVG 内部属性动画（dashoffset / opacity / filter）必然触发**整张
		 * SVG** 重绘 + 重光栅化，连静止的柔光层也跟着重绘。而 canvas 是独立的
		 * 位图合成层，每帧只上传一张小位图，SVG / 卡片 / HUD 一概不动。
		 *
		 * 代价：canvas 里的光斑不参与 SVG 的 viewBox 缩放（我们用 CSS transform
		 * 缩放整个 canvas，画布内容按 1:1 画、整体跟着缩，所以一致）。
		 */
		let flowCanvas = null;
		let flowCtx = null;
		let flowRaf = 0;
		const flowEdges = new Set();
		let flowT0 = 0;

		function ensureFlowCanvas() {
			if (flowCanvas) return flowCanvas;
			const geo0 = geo;
			if (!geo0) return null;
			flowCanvas = document.createElement("canvas");
			flowCanvas.className = "flograph-flow";
			flowCanvas.width = Math.max(1, Math.round(geo0.contentW));
			flowCanvas.height = Math.max(1, Math.round(geo0.contentH));
			canvas.appendChild(flowCanvas);
			flowCtx = flowCanvas.getContext("2d");
			return flowCanvas;
		}

		function drawFlow(now) {
			flowRaf = 0;
			if (!flowCtx || !flowCanvas) return;
			const g2 = flowCtx;
			g2.clearRect(0, 0, flowCanvas.width, flowCanvas.height);
			const t = now - flowT0;
			for (const e of flowEdges) {
				const len = e.flowLen;
				if (!len || !e.flowPts) continue;
								const at = (dist) => {
					const u = Math.max(0, Math.min(1, dist / len)) * (e.flowPts.length - 1);
					const i = Math.min(e.flowPts.length - 2, Math.floor(u));
					const f = u - i;
					const a = e.flowPts[i], b = e.flowPts[i + 1];
					return [a[0] + (b[0] - a[0]) * f, a[1] + (b[1] - a[1]) * f];
				};
				g2.lineCap = "round";
				const barPh = ((t + e.barOffset) % e.barMs) / e.barMs * (len + e.barLen);
				const dotPh = ((t + e.dotOffset) % e.dotMs) / e.dotMs * (len + 8);
				/* 长条：一段带线性渐变的 stroke —— 头亮尾淡。
				 * 之前按 6px 分段各自设 globalAlpha 再叠画，接缝处互相覆盖，
				 * 结果整条被稀释到几乎看不见（litPixels 3792 → 1395）。 */
				const tail = barPh - e.barLen;
				const pHead = at(barPh), pTail = at(tail);
				const grad = g2.createLinearGradient(pTail[0], pTail[1], pHead[0], pHead[1]);
				const col = e.flowColor || "rgba(190,210,255,0.95)";
				grad.addColorStop(0, "rgba(190,210,255,0)");
				grad.addColorStop(1, col);
				g2.beginPath();
				for (let d = tail; d <= barPh; d += 3) {
					const q = at(d);
					if (d === tail) g2.moveTo(q[0], q[1]); else g2.lineTo(q[0], q[1]);
				}
				g2.globalAlpha = 1;
				g2.strokeStyle = grad;
				g2.lineWidth = 4.2;
				g2.shadowColor = e.flowColor || "rgba(150,190,255,0.9)";
				g2.shadowBlur = 10;
				g2.stroke();
				g2.shadowBlur = 0;
								const dotU = ((t + e.dotOffset) % e.dotMs) / e.dotMs;
				const hd = at(dotU * len);
				const edgeFade = Math.min(1, Math.min(dotU, 1 - dotU) * 12);
				const pulse = 0.78 + 0.22 * Math.sin((t + e.dotOffset) / 260);
				g2.globalAlpha = 0.95 * edgeFade;
				g2.beginPath();
				g2.arc(hd[0], hd[1], 2.6 * pulse, 0, Math.PI * 2);
				g2.fillStyle = "rgba(255,255,255,0.95)";
				g2.fill();
				g2.globalAlpha = 1;
			}
			if (flowEdges.size) flowRaf = requestAnimationFrame(drawFlow);
		}

		function startFlow(e, len, drawMs) {
			if (reduceNow()) return;
			if (!e.g || !e.core) return;
			const flowMs = Math.max(1600, Math.min(3600, Math.round((lastStepMs || 900) * 2.2)));
			e.g.style.setProperty("--silk-flow", (flowMs / 1000).toFixed(3) + "s");
			e.g.classList.add("is-flow");
					const shim = e.g.querySelector(".sl-shim");
			if (shim) {
				if (e.shimAnim) e.shimAnim.cancel();
				shim.style.opacity = "0";
			}
			if (!len || !e.core.getPointAtLength) return;
			if (!ensureFlowCanvas()) return;
						const n = Math.max(2, Math.ceil(len / 6));
			const pts = new Array(n + 1);
			for (let i = 0; i <= n; i++) {
				const pt = e.core.getPointAtLength((len * i) / n);
				pts[i] = [pt.x, pt.y];
			}
			e.flowPts = pts;
			e.flowLen = len;
			e.flowMs = flowMs;
			const seed = (e.i == null ? edgeItems.indexOf(e) : e.i) + 1;
			const rnd = (k) => {
				const x = Math.sin(seed * 12.9898 + k * 78.233) * 43758.5453;
				return x - Math.floor(x);
			};
						e.barMs = Math.round(flowMs * (1.0 + rnd(1) * 0.9));
			e.barOffset = Math.round(rnd(2) * e.barMs);
			e.barLen = Math.round(18 + rnd(3) * 26);
						e.dotMs = Math.round(e.barMs / (1.6 + rnd(4) * 1.2));
			e.dotOffset = Math.round(rnd(5) * e.dotMs);
			const cs = getComputedStyle(e.g);
			e.flowColor = cs.getPropertyValue("--state").trim() || "";
			if (!flowEdges.size) flowT0 = performance.now();
			flowEdges.add(e);
			if (!flowRaf) flowRaf = requestAnimationFrame(drawFlow);
		}

		function stopFlowAll() {
			for (const e of flowEdges) {
				if (e.shimAnim) { e.shimAnim.cancel(); e.shimAnim = null; }
			}
			flowEdges.clear();
			if (flowRaf) { cancelAnimationFrame(flowRaf); flowRaf = 0; }
			if (flowCtx && flowCanvas) flowCtx.clearRect(0, 0, flowCanvas.width, flowCanvas.height);
		}

		/* 运行中切到减少动效：startFlow 的提前返回只管新建，停掉已在跑的 shim 靠这段（切回 no-preference 不重建：反推相位会闪，等下次 reveal/replay 恢复）。 */
		const reduceMq = window.matchMedia
			? window.matchMedia("(prefers-reduced-motion: reduce)")
			: null;

		function onReduceMotionChange() {
			if (!reduceNow()) return;
			for (const e of edgeItems) {
				if (e.shimAnim) {
					e.shimAnim.cancel();
					e.shimAnim = null;
				}
				e.g.classList.remove("is-flow");
			}
		}

		if (reduceMq && reduceMq.addEventListener) {
			reduceMq.addEventListener("change", onReduceMotionChange);
		}

		function resetReveal() {
			clearTimers();
			container.classList.remove("is-playing", "is-growing");
			for (const rec of nodeEls.values()) {
				rec.el.classList.remove("is-pre", "is-hot", "is-pulse");
				if (!rec.participates) rec.el.classList.add("is-in");
			}
			for (const e of edgeItems) {
				e.g.classList.remove("is-on", "is-loop", "is-flow");
				if (e.core) {
					e.core.classList.remove("is-pre");
					if (e.core.getAnimations) e.core.getAnimations().forEach((a) => a.cancel());
					delete e.core.dataset.animated;
					e.core.style.strokeDasharray = "";
					e.core.style.strokeDashoffset = "";
					e.core.setAttribute("marker-end", e.marker);
				}
				for (const p of e.g.querySelectorAll(".sl-under, .sl-mid")) {
					if (p.getAnimations) p.getAnimations().forEach((a) => a.cancel());
					p.style.strokeDasharray = "";
					p.style.strokeDashoffset = "";
				}
				if (e.label) e.label.classList.add("is-pre");
				if (e.badge) e.badge.classList.remove("is-loop");
				if (e.bead) e.bead.style.opacity = "";
				if (e.shimAnim) {
					e.shimAnim.cancel();
					e.shimAnim = null;
				}
				const shim = e.g.querySelector(".sl-shim");
				if (shim) {
					shim.style.strokeDasharray = "";
					shim.style.strokeDashoffset = "";
				}
			}
			/* 重播必须停 canvas 流光：上面只清 shimAnim，flowEdges 与 rAF 还留着。 */
			stopFlowAll();
			setProgress(0);
			hudActive.textContent = tt("graph.silk_ready", "\u51c6\u5907\u56de\u653e");
		}

		/**
		 * 把一条边"沿着路径画出来"。
		 *
		 * 演示页只有 core 有 dashoffset，under/mid 是跟着整组 opacity 淡入的；
		 * 丝带加粗后那样会像"整条线一起淡入"。这里 under/mid/core 三层都用实测
		 * 长度做 dasharray/dashoffset，从源点一起长出来，才是真正的"流向流出"。
		 *
		 * 仍用实测长度而不是 pathLength=1：E2E 的「逐段描出」断言要求
		 * computedDash > 1 且 0 < |offset| < dash-0.5。
		 */
		function drawEdge(e) {
			const path = e.core;
			if (!path) return;
			if (path.dataset.animated === "1") {
				if (e.label) e.label.classList.remove("is-pre");
				if (e.onDrawn) e.onDrawn();
				return;
			}
			path.classList.remove("is-pre");
			path.dataset.animated = "1";
			e.g.classList.add("is-on");

			const ribbon = [e.g.querySelector(".sl-under"), e.g.querySelector(".sl-mid")].filter(Boolean);

			const finish = () => {
				path.style.strokeDasharray = "";
				path.style.strokeDashoffset = "";
				path.setAttribute("marker-end", e.marker);
				for (const p of ribbon) {
					p.style.strokeDasharray = "";
					p.style.strokeDashoffset = "";
				}
				if (e.label) e.label.classList.remove("is-pre");
				if (e.loopback) {
					e.g.classList.add("is-loop");
					if (e.badge) e.badge.classList.add("is-loop");
				}
			};

			const len = path.getTotalLength ? path.getTotalLength() : 0;
			if (len > 0 && typeof path.animate === "function") {
				path.style.strokeDasharray = String(len);
				path.style.strokeDashoffset = String(len);
				for (const p of ribbon) {
					p.style.strokeDasharray = String(len);
					p.style.strokeDashoffset = String(len);
				}
				// 箭头等画完再出现，否则"线还没到、箭头先杵在那儿"
				path.removeAttribute("marker-end");
				// 描出时长跟着拍长走：0.5× 时不是"拍子慢了、线还是 400ms 唰一下"。
				const drawMs = Math.max(300, Math.min(1200, (lastStepMs || 900) * 0.7));
				const ribbonAnims = ribbon.map((p) =>
					p.animate(
						[{ strokeDashoffset: String(len) }, { strokeDashoffset: "0" }],
						{ duration: drawMs, easing: "cubic-bezier(0.35, 0, 0.25, 1)", fill: "forwards" },
					),
				);
				const anim = path.animate(
					[{ strokeDashoffset: String(len) }, { strokeDashoffset: "0" }],
					{ duration: drawMs, easing: "cubic-bezier(0.35, 0, 0.25, 1)", fill: "forwards" },
				);
				anim.onfinish = () => {
					anim.cancel();
					for (const a of ribbonAnims) a.cancel();
					finish();
					startFlow(e, len, drawMs);
					if (e.onDrawn) e.onDrawn();
				};
				return;
			}
			finish();
			if (e.onDrawn) e.onDrawn();
		}

		/** 点亮一个能力：第一次去 is-pre（+ is-in + is-hot）；再来一次就脉冲 480ms。 */
		function lightNode(id) {
			const rec = nodeEls.get(id);
			if (!rec) return;
			const el = rec.el;
			if (el.classList.contains("is-pre")) {
				el.classList.remove("is-pre");
				el.classList.add("is-in", "is-hot");
				later(() => el.classList.remove("is-hot"), 950);
				// 回边的 badge 不在这里亮：节点点亮时那条边还没画出来，
				// badge 先出现会像「线还没到、标签先杵在那儿」（实测）。
					return;
			}
			el.classList.remove("is-pulse");
			void el.offsetWidth; // 强制重排，让动画能重新开始
			el.classList.add("is-pulse");
			later(() => el.classList.remove("is-pulse"), 480);
		}

		/** 画"进入这一拍"的边：按 (from,to[,port]) 匹配，触发器那条按 to 匹配。 */
		function drawIncoming(b) {
			const from = b.from || "";
			for (const e of edgeItems) {
				if (!e.walked) continue;
				if (from) {
					if (e.from !== from || e.to !== b.cap) continue;
					if (b.port && e.port && e.port !== b.port) continue;
				} else if (e.from !== ROOT_ID || e.to !== b.cap) {
					continue;
				}
				drawEdge(e);
			}
		}

		function showFinal() {
			resetReveal();
			container.classList.remove("is-growing");
			for (const rec of nodeEls.values()) rec.el.classList.add("is-in");
			for (const e of edgeItems) {
				if (!e.walked) continue;
				e.g.classList.add("is-on");
				const len = e.core.getTotalLength ? e.core.getTotalLength() : 0;
				if (len > 0) startFlow(e, len, 0);
				e.core.classList.remove("is-pre");
				e.core.dataset.animated = "1";
				e.core.setAttribute("marker-end", e.marker);
				if (e.label) e.label.classList.remove("is-pre");
				if (e.loopback) {
					e.g.classList.add("is-loop");
					if (e.badge) e.badge.classList.add("is-loop");
				}
			}
			setProgress(totalSec);
			hudActive.textContent = doneLabel();
			settleBar();
		}

		/**
		 * 把整张图摆成"一拍还没开始"的定格：参与的节点/走过的边压暗、连线
		 * 全部收起（`.sl-edge` 没有 `is-on` = opacity 0）、进度归零、HUD 回到
		 * "准备回放"。
		 *
		 * 入场播放和「先定格、等有人看再播」（idle，见 mount options）共用这一段：
		 * 两处的第一帧必须完全一致。否则就会先摆出"终态"、再清空重播 —— 用户
		 * 看到的第一眼是一张**已经连好线**的图，而不是"还没开始"。
		 */
		function armReveal() {
			resetReveal();
					container.classList.add("is-growing");
			// 只压暗**参与这次执行**的元素：剪枝节点与 muted 边本来就"没走"，
			// 再压暗一次会在动画结束时"慢慢浮出来"，看起来像最后又跑了一步。
			for (const rec of nodeEls.values()) {
				if (rec.participates) rec.el.classList.add("is-pre");
			}
			for (const e of edgeItems) {
				if (e.walked) e.core.classList.add("is-pre");
			}
			if (barSettled) {
				// 重播：上一次的结论作废，回到"只说规模"的进行时文案
				barSettled = false;
				barMeta.textContent = barMetaPrefix;
				barDot.classList.remove(...outcome.reset);
			}
		}

		function playEnter(force) {
			followWindow = !!force;
			if (force) autoFollow = true;
			if (!force && reduceNow()) {
				showFinal();
				return;
			}
			// 触发器那一拍也算：单任务链路（源 → 能力）仍然可播。
			if (beats.length + (ROOT_ID && nodeById.has(ROOT_ID) ? 1 : 0) < 2) {
				showFinal();
				return;
			}
			armReveal();
			// 预览重播从**起点**开始（相机也回去）：否则上一轮的尾巴还在屏上，
			// 新的一轮却从左边开始点亮 —— 用户会以为这一轮在播别的东西。
			if (preview) resetCamera();

			const speed = revealSpeed > 0 ? revealSpeed : 1;
			// 900ms/拍：12 步约 10.8s；0.5× = 1800ms/拍（约 24s），
			// 让"看清一步"优先于"快点放完"。
			// 预览不同：它的节拍是**边的数量**（大图可能几十条），按 900ms/拍
			// 会变成一分钟的等待。所以把总时长压在 ~7s 内（小图仍然从容）；
			/* 事件驱动：节点被点亮后自己过一段时间再出边，画完再点亮下游。
			 * 不再是全局节拍表 —— 同一 depth 的兄弟各自计时、并发进行。 */
			const stepMs = preview
				? Math.max(160, Math.min(900 / speed, 7000 / Math.max(1, beats.length + 1)))
				: Math.max(180, 900 / speed);
			lastStepMs = stepMs;

			container.classList.add("is-playing");
			animated = true;

			/* 出边按 from 归并：节点点亮时把它的所有出边一起发出去（1:N 同步画）。 */
			const outsOf = new Map();
			for (const b of beats) {
				const k = b.from || ROOT_ID;
				if (!outsOf.has(k)) outsOf.set(k, []);
				outsOf.get(k).push(b);
			}
			let pending = 0;
			const startedAt = Date.now();
			const fire = (cap) => {
				const outs = outsOf.get(cap) || [];
				if (!outs.length) return;
				pending++;
				later(() => {
					let left = outs.length;
					const arrived = () => {
						if (--left > 0) return;
						pending--;
						for (const b of outs) arrive(b.cap);
						if (pending === 0 && !fired) settle();
					};
					for (const b of outs) {
						const from = b.from || "";
						let matched = 0;
						for (const e of edgeItems) {
							if (!e.walked || e.from !== from || e.to !== b.cap) continue;
							if (b.port && e.port && e.port !== b.port) continue;
							matched++;
							e.onDrawn = arrived;
							drawEdge(e);
						}
						if (!matched) arrived();
					}
				}, stepMs * 0.6);
			};
			/* 每节点只到达一次：review ⇄ fix 双向回边会无限循环（实测 10s 内 7432 次 class 变化）。 */
			const arrivedCaps = new Set();
			const arrive = (cap) => {
				if (arrivedCaps.has(cap)) return;
				arrivedCaps.add(cap);
				lightNode(cap);
				const rec = nodeEls.get(cap);
				const no = stepNoOf(cap);
				hudActive.textContent =
					(no ? String(no).padStart(2, "0") : "--") + " \u00b7 " + ((rec && rec.node.label) || cap);
				fire(cap);
			};
			let fired = false;
			const settle = () => {
				fired = true;
				clearTimers();
				container.classList.remove("is-playing");
				setProgress(totalSec);
				hudActive.textContent = doneLabel();
				settleBar();
				if (preview) backToStart();
			};
			ticker = setInterval(() => {
				if (!container.isConnected) {
					clearTimers();
					return;
				}
				setProgress(Math.min(totalSec, ((Date.now() - startedAt) / stepMs) * 0.5));
			}, 40);

			if (trigger) {
				lightNode(ROOT_ID);
				hudActive.textContent = tt("graph.silk_source", "\u6e90") + " \u00b7 " + (trigger.label || ROOT_ID);
			}
			fire(trigger ? ROOT_ID : (beats[0] && beats[0].from) || ROOT_ID);
		}

		if (!carryZoom && !prevSnap) {
			fit(false, false);
					followOff = true;
		}

		if (prevSnap) showFinal();
		else if (options.animate) playEnter();
		else if (options.idle) armReveal();
		else showFinal();

		/* 首帧后量一次：命中溢出才显示拖动提示（数据/布局都定下来了才算数） */
		syncOverflow();
		requestAnimationFrame(syncOverflow);

		return {
			fit: fit,
			zoomBy: zoomBy,
			setFullscreen: setFullscreen,
			isFullscreen: () => fullscreen,
			replay: () => playEnter(true),
				setLiveFlow(on) {
				liveFlow = !!on;
				container.classList.toggle("is-live-flow", liveFlow);
				if (!liveFlow) stopFlowAll();
			},
			hasUserZoom: () => userZoom,
			carryZoomState: () => ({ userZoom: userZoom, zoom: zoom }),
			setPrunedHidden(on) {
				if (!!on === hidePruned) return;
				const prev = { scrollLeft: scroll.scrollLeft, scrollTop: scroll.scrollTop };
				hidePruned = !!on;
				opts.hidePruned = hidePruned;
				const api = mountSilk(container, opts);
				scroll.scrollLeft = prev.scrollLeft;
				scroll.scrollTop = prev.scrollTop;
				return api;
			},
			isPrunedHidden: () => hidePruned,
			isLiveFlow: () => liveFlow,
			zoom: () => zoom,
			minZoom: () => minZoom,
			destroy() {
				clearTimers();
				if (rafResize) cancelAnimationFrame(rafResize);
				rafResize = 0;
				if (fullscreen) setFullscreen(false);
				window.removeEventListener("keydown", onFsKey);
				window.removeEventListener("resize", onResize);
				scroll.removeEventListener("pointerdown", onPointerDown);
				stopFlowAll();
				if (flowCanvas) { flowCanvas.remove(); flowCanvas = null; flowCtx = null; }
				scroll.removeEventListener("wheel", onWheel);
				scroll.removeEventListener("wheel", onStopFollow);
				scroll.removeEventListener("touchstart", onStopFollow);
				scroll.removeEventListener("keydown", onScrollKey);
				scroll.removeEventListener("scroll", onScrollOverflow);
				if (overflowRaf) cancelAnimationFrame(overflowRaf);
				overflowRaf = 0;
				document.removeEventListener("click", onLegendDocClick, true);
				document.removeEventListener("keydown", onLegendKey);
				if (reduceMq && reduceMq.removeEventListener) {
					reduceMq.removeEventListener("change", onReduceMotionChange);
				}
				if (ro) ro.disconnect();
				container.replaceChildren();
				container.classList.remove("flograph", "flograph--silk", "is-playing", "is-vertical");
				container.style.removeProperty("--silk-h");
			},
			_debug: {
				nodes: () => nodes.map((n) => ({ id: n.id, label: n.label, kind: n.kind })),
				attemptRows: (cap) => {
					const n = nodes.find((x) => x.id === cap || x.cap === cap);
					return n && n.attemptRows ? n.attemptRows : [];
				},
				edges: () => edgeItems.map((e) => ({ from: e.from, to: e.to, port: e.port })),
				fullscreen: () => fullscreen,
				animated: () => animated,
				preview: () => preview,
				revealStep: () => lastStepMs,
				scale: () => zoom,
				contentSize: () => ({ w: geo ? geo.contentW : 0, h: geo ? geo.contentH : 0 }),
			},
		};
	}

	window.FlowGraph = { mount };
})();
