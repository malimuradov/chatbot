"""Document loaders: Markdown, HTML, PDF, DOCX, TXT -> structure-aware blocks."""

from __future__ import annotations

import hashlib
import re
import unicodedata
import zipfile
from dataclasses import dataclass, field
from html.parser import HTMLParser
from pathlib import Path
from typing import Iterable
from xml.etree import ElementTree as ET

import yaml

from studio.text import script_language

INLINE_MD_RE = re.compile(
    r"!\[[^\]]*\]\([^)]*\)"          # images
    r"|\[([^\]]+)\]\([^)]*\)"        # links -> text
    r"|`([^`]*)`"                    # inline code
    r"|(\*\*|__|\*|_|~~)"            # emphasis markers
)
HTML_TAG_RE = re.compile(r"<[^>]+>")
HEADING_MD_RE = re.compile(r"^(#{1,6})\s+(.*?)\s*#*\s*$")
LIST_MD_RE = re.compile(r"^\s*(?:[-*+]|\d+[.)])\s+(.*)$")
FENCE_RE = re.compile(r"^\s*(```|~~~)")
FRONTMATTER_RE = re.compile(r"\A---\s*\n(.*?)\n---\s*\n", re.S)


@dataclass(slots=True)
class Block:
    text: str
    level: int = 0


@dataclass(slots=True)
class LoadedDoc:
    doc_id: str
    title: str
    source: str
    lang: str
    blocks: list[Block] = field(default_factory=list)
    metadata: dict[str, str] = field(default_factory=dict)
    content_hash: str = ""
    warnings: list[str] = field(default_factory=list)


class LoaderError(ValueError):
    pass


def slugify(value: str) -> str:
    value = unicodedata.normalize("NFKD", value)
    value = value.encode("ascii", "ignore").decode("ascii").lower()
    value = re.sub(r"[^a-z0-9]+", "-", value).strip("-")
    return value or "doc"


def _title_from_stem(path: Path) -> str:
    stem = path.stem.replace("_", " ").replace("-", " ").strip()
    return stem[:1].upper() + stem[1:] if stem else "Untitled"


def clean_inline(text: str) -> str:
    text = INLINE_MD_RE.sub(lambda m: m.group(1) or m.group(2) or "", text)
    text = HTML_TAG_RE.sub("", text)
    return re.sub(r"\s+", " ", text).strip()


def _coerce_meta(raw: dict[str, object]) -> dict[str, str]:
    meta: dict[str, str] = {}
    for key, value in raw.items():
        if value is None:
            continue
        if isinstance(value, (list, tuple)):
            meta[str(key)] = ", ".join(str(v) for v in value)
        else:
            meta[str(key)] = str(value)
    return meta


def load_markdown(path: Path) -> LoadedDoc:
    text = path.read_text(encoding="utf-8", errors="replace")
    front: dict[str, str] = {}
    m = FRONTMATTER_RE.match(text)
    if m:
        try:
            parsed = yaml.safe_load(m.group(1)) or {}
            if isinstance(parsed, dict):
                front = _coerce_meta(parsed)
        except yaml.YAMLError as exc:
            raise LoaderError(f"{path}: invalid frontmatter: {exc}") from exc
        text = text[m.end() :]

    blocks: list[Block] = []
    heading_title: str | None = None
    para: list[str] = []
    in_fence = False
    fence_lines: list[str] = []

    def flush() -> None:
        nonlocal para
        if para:
            joined = " ".join(para).strip()
            if joined:
                blocks.append(Block(joined, 0))
            para = []

    for line in text.splitlines():
        if FENCE_RE.match(line):
            if in_fence:
                code = "\n".join(fence_lines).strip()
                if code:
                    blocks.append(Block(code, 0))
                fence_lines = []
                in_fence = False
            else:
                flush()
                in_fence = True
            continue
        if in_fence:
            fence_lines.append(line)
            continue
        if not line.strip():
            flush()
            continue
        heading = HEADING_MD_RE.match(line)
        if heading:
            flush()
            level = len(heading.group(1))
            title = clean_inline(heading.group(2))
            if title:
                if level == 1 and heading_title is None:
                    heading_title = title
                blocks.append(Block(title, level))
            continue
        item = LIST_MD_RE.match(line)
        if item:
            flush()
            content = clean_inline(item.group(1))
            if content:
                blocks.append(Block(f"• {content}", 0))
            continue
        if line.lstrip().startswith("|"):
            flush()
            cells = [c.strip() for c in line.strip().strip("|").split("|")]
            if cells and not all(set(c) <= set("-: ") for c in cells):
                content = clean_inline(" — ".join(c for c in cells if c))
                if content:
                    blocks.append(Block(content, 0))
            continue
        para.append(line.strip())
    flush()
    if in_fence and fence_lines:
        blocks.append(Block("\n".join(fence_lines).strip(), 0))

    title = front.get("title") or heading_title or _title_from_stem(path)
    lang = front.get("lang") or script_language(text)
    meta = {k: v for k, v in front.items() if k not in ("title", "lang")}
    return _finish(path, title, lang, blocks, meta)


class _HtmlBlocks(HTMLParser):
    BLOCK_TAGS = {
        "p", "li", "td", "th", "div", "section", "article", "br", "tr",
        "h1", "h2", "h3", "h4", "h5", "h6", "pre", "blockquote", "dt", "dd",
    }
    SKIP_TAGS = {"script", "style", "noscript", "svg"}

    def __init__(self) -> None:
        super().__init__(convert_charrefs=True)
        self.blocks: list[Block] = []
        self.title: str | None = None
        self.html_lang: str | None = None
        self._buf: list[str] = []
        self._heading: int = 0
        self._skip_depth = 0
        self._in_title = False

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        if tag in self.SKIP_TAGS:
            self._skip_depth += 1
            return
        if tag == "html":
            for key, value in attrs:
                if key == "lang" and value:
                    self.html_lang = value.split("-")[0].lower()
        if tag == "title":
            self._in_title = True
        m = re.fullmatch(r"h([1-6])", tag)
        if m:
            self._flush()
            self._heading = int(m.group(1))
            return
        if tag in self.BLOCK_TAGS:
            self._flush()

    def handle_endtag(self, tag: str) -> None:
        if tag in self.SKIP_TAGS:
            self._skip_depth = max(0, self._skip_depth - 1)
            return
        if tag == "title":
            self._in_title = False
        if re.fullmatch(r"h[1-6]", tag):
            self._flush()
            self._heading = 0
            return
        if tag in self.BLOCK_TAGS:
            self._flush()

    def handle_data(self, data: str) -> None:
        if self._skip_depth:
            return
        if self._in_title:
            if self.title is None:
                self.title = data.strip() or None
            return
        if data.strip():
            self._buf.append(data)

    def _flush(self) -> None:
        text = re.sub(r"\s+", " ", " ".join(self._buf)).strip()
        self._buf = []
        if text:
            self.blocks.append(Block(text, self._heading))

    def close(self) -> None:
        super().close()
        self._flush()


def load_html(path: Path) -> LoadedDoc:
    parser = _HtmlBlocks()
    parser.feed(path.read_text(encoding="utf-8", errors="replace"))
    parser.close()
    title = parser.title or _title_from_stem(path)
    heading = next((b.text for b in parser.blocks if b.level == 1), None)
    if (not parser.title or parser.title.lower() in ("document", "untitled")) and heading:
        title = heading
    text = " ".join(b.text for b in parser.blocks)
    lang = parser.html_lang if parser.html_lang in ("ru", "en") else script_language(text)
    return _finish(path, title, lang, parser.blocks, {})


def load_txt(path: Path) -> LoadedDoc:
    text = path.read_text(encoding="utf-8", errors="replace")
    blocks: list[Block] = []
    para: list[str] = []
    for line in text.splitlines():
        if not line.strip():
            if para:
                blocks.append(Block(" ".join(para).strip(), 0))
                para = []
            continue
        para.append(line.strip())
    if para:
        blocks.append(Block(" ".join(para).strip(), 0))
    title = _title_from_stem(path)
    first = blocks[0].text if blocks else ""
    if first and len(first) < 80 and not first.endswith("."):
        title = first
        blocks = blocks[1:]
    return _finish(path, title, script_language(text), blocks, {})


def load_pdf(path: Path) -> LoadedDoc:
    try:
        from pypdf import PdfReader
    except ImportError as exc:  # pragma: no cover
        raise LoaderError("pypdf is required for PDF ingest") from exc
    reader = PdfReader(str(path))
    blocks: list[Block] = []
    for page_no, page in enumerate(reader.pages, start=1):
        text = (page.extract_text() or "").strip()
        if not text:
            continue
        blocks.append(Block(f"Page {page_no}", 2))
        for para in re.split(r"\n\s*\n", text):
            cleaned = re.sub(r"\s+", " ", para).strip()
            if cleaned:
                blocks.append(Block(cleaned, 0))
    title = None
    try:
        meta_title = (reader.metadata or {}).get("/Title")
        if meta_title:
            title = str(meta_title).strip()
    except Exception:  # pragma: no cover - malformed metadata
        title = None
    text_all = " ".join(b.text for b in blocks)
    return _finish(path, title or _title_from_stem(path), script_language(text_all), blocks, {})


W_NS = "{http://schemas.openxmlformats.org/wordprocessingml/2006/main}"
DC_NS = "{http://purl.org/dc/elements/1.1/}"


def load_docx(path: Path) -> LoadedDoc:
    blocks: list[Block] = []
    title: str | None = None
    with zipfile.ZipFile(path) as zf:
        try:
            core = ET.fromstring(zf.read("docProps/core.xml"))
            node = core.find(f"{DC_NS}title")
            if node is not None and (node.text or "").strip():
                title = node.text.strip()
        except (KeyError, ET.ParseError):
            pass
        xml = ET.fromstring(zf.read("word/document.xml"))
        body = xml.find(f"{W_NS}body")
        if body is None:
            raise LoaderError(f"{path}: docx body missing")
        for child in body:
            if child.tag == f"{W_NS}p":
                text = "".join(t.text or "" for t in child.iter(f"{W_NS}t")).strip()
                if not text:
                    continue
                style = ""
                ppr = child.find(f"{W_NS}pPr")
                if ppr is not None:
                    style_node = ppr.find(f"{W_NS}pStyle")
                    if style_node is not None:
                        style = style_node.get(f"{W_NS}val", "")
                level = 0
                m = re.match(r"(?i)heading\s*(\d)", style)
                if m:
                    level = max(1, min(6, int(m.group(1))))
                elif style.lower() == "title":
                    level = 1
                if level == 1 and title is None:
                    title = text
                blocks.append(Block(text, level))
            elif child.tag == f"{W_NS}tbl":
                for row in child.iter(f"{W_NS}tr"):
                    cells = [
                        "".join(t.text or "" for t in cell.iter(f"{W_NS}t")).strip()
                        for cell in row.iter(f"{W_NS}tc")
                    ]
                    joined = " | ".join(c for c in cells if c)
                    if joined:
                        blocks.append(Block(joined, 0))
    text_all = " ".join(b.text for b in blocks)
    return _finish(path, title or _title_from_stem(path), script_language(text_all), blocks, {})


def _finish(
    path: Path, title: str, lang: str, blocks: list[Block], metadata: dict[str, str]
) -> LoadedDoc:
    text = "\n".join(b.text for b in blocks)
    return LoadedDoc(
        doc_id=slugify(path.stem),
        title=title.strip(),
        source=str(path).replace("\\", "/"),
        lang=lang if lang in ("ru", "en") else "und",
        blocks=blocks,
        metadata=metadata,
        content_hash=hashlib.sha256(text.encode("utf-8")).hexdigest(),
    )


LOADERS = {
    ".md": load_markdown,
    ".markdown": load_markdown,
    ".html": load_html,
    ".htm": load_html,
    ".txt": load_txt,
    ".pdf": load_pdf,
    ".docx": load_docx,
}


def _matches(rel: str, patterns: Iterable[str]) -> bool:
    import fnmatch

    for pattern in patterns:
        pat = pattern.replace("\\", "/")
        if fnmatch.fnmatch(rel, pat):
            return True
        if pat.startswith("**/") and fnmatch.fnmatch(rel, pat[3:]):
            return True
    return False


def iter_source_files(
    roots: list[str | Path], include: list[str], exclude: list[str]
) -> list[Path]:
    files: list[Path] = []
    for root in roots:
        root_path = Path(root)
        if not root_path.exists():
            continue
        if root_path.is_file():
            files.append(root_path)
            continue
        for candidate in root_path.rglob("*"):
            if not candidate.is_file():
                continue
            rel = candidate.relative_to(root_path).as_posix()
            if not _matches(rel, include):
                continue
            if _matches(rel, exclude):
                continue
            if candidate.suffix.lower() not in LOADERS:
                continue
            files.append(candidate)
    return sorted(set(files), key=lambda p: p.as_posix())


def load_documents(
    roots: list[str | Path], include: list[str], exclude: list[str]
) -> tuple[list[LoadedDoc], list[str]]:
    warnings: list[str] = []
    docs: list[LoadedDoc] = []
    seen_hashes: set[str] = set()
    seen_ids: set[str] = set()
    for path in iter_source_files(roots, include, exclude):
        loader = LOADERS[path.suffix.lower()]
        try:
            doc = loader(path)
        except LoaderError:
            raise
        except Exception as exc:
            raise LoaderError(f"{path}: {exc}") from exc
        if doc.content_hash in seen_hashes:
            warnings.append(f"{path}: duplicate content, skipped")
            continue
        base_id = doc.doc_id
        suffix = 2
        while doc.doc_id in seen_ids:
            doc.doc_id = f"{base_id}-{suffix}"
            suffix += 1
        seen_ids.add(doc.doc_id)
        seen_hashes.add(doc.content_hash)
        docs.append(doc)
    return docs, warnings
