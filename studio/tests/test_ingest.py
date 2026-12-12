from __future__ import annotations

import zipfile

from studio.config import ChunkConfig
from studio.ingest.chunker import chunk_document, chunk_documents, split_sentences
from studio.ingest.loaders import (
    LoadedDoc,
    load_docx,
    load_documents,
    load_html,
    load_markdown,
    load_txt,
    slugify,
)

MARKDOWN = """---
title: VPN troubleshooting
lang: en
labels: vpn, troubleshooting
---

# VPN troubleshooting

Intro paragraph that explains the guide. It has two sentences.

## Error 789

Error 789 means the L2TP tunnel failed. Switch the tunnel type to IKEv2.
If the router blocks UDP, enable TCP mode on port 443.

## macOS

Error 868 means the gateway name could not be resolved.
"""


def test_markdown_frontmatter_headings_and_sections(tmp_path):
    path = tmp_path / "vpn-troubleshooting.md"
    path.write_text(MARKDOWN, encoding="utf-8")
    doc = load_markdown(path)
    assert doc.title == "VPN troubleshooting"
    assert doc.lang == "en"
    assert doc.doc_id == "vpn-troubleshooting"
    assert doc.metadata == {"labels": "vpn, troubleshooting"}

    chunks = chunk_document(doc, ChunkConfig(max_tokens=220, overlap_tokens=0, min_tokens=1))
    assert chunks
    sections = [c.section for c in chunks]
    assert "VPN troubleshooting > Error 789" in sections
    assert "VPN troubleshooting > macOS" in sections
    for chunk in chunks:
        assert chunk.doc_id == doc.doc_id
        assert chunk.lang == "en"
        assert chunk.text.startswith(chunk.section)
        assert chunk.tokens > 0


def test_chunker_splits_long_paragraphs_and_overlaps(tmp_path):
    sentences = [f"Sentence number {i} talks about the VPN tunnel and error codes." for i in range(40)]
    path = tmp_path / "long.md"
    path.write_text("# Long\n\n" + " ".join(sentences) + "\n", encoding="utf-8")
    doc = load_markdown(path)
    chunks = chunk_document(doc, ChunkConfig(max_tokens=120, overlap_tokens=20, min_tokens=1))
    assert len(chunks) >= 3
    for chunk in chunks:
        assert chunk.tokens <= 120

    prefix = chunks[0].section + "\n\n"
    body1 = chunks[0].text[len(prefix) :]
    body2 = chunks[1].text[len(prefix) :]
    assert split_sentences(body1)[-1] in body2, "overlap sentence missing from the next chunk"


def test_chunker_merges_tiny_fragments(tmp_path):
    path = tmp_path / "tiny.md"
    path.write_text("# Tiny\n\nShort.\n\nAlso short.\n", encoding="utf-8")
    doc = load_markdown(path)
    chunks = chunk_document(doc, ChunkConfig(max_tokens=220, overlap_tokens=0, min_tokens=24))
    assert len(chunks) == 1
    assert "Short." in chunks[0].text and "Also short." in chunks[0].text


def test_txt_loader_uses_short_first_line_as_title(tmp_path):
    path = tmp_path / "oplata.txt"
    path.write_text(
        "Оплата и возврат\n\nAurora VPN продаётся по подписке на месяц или на год.\n",
        encoding="utf-8",
    )
    doc = load_txt(path)
    assert doc.title == "Оплата и возврат"
    assert doc.lang == "ru"
    assert doc.blocks and "подписке" in doc.blocks[0].text
    assert doc.metadata == {}


def test_html_loader_uses_title_and_headings(tmp_path):
    path = tmp_path / "security.html"
    path.write_text(
        """<!DOCTYPE html>
<html lang="en"><head><title>Account security</title></head>
<body>
<h1>Account security</h1>
<p>Reset your password.</p>
<h2>Reset</h2>
<script>alert('ignored')</script>
<p>Use the forgot password link.</p>
</body></html>""",
        encoding="utf-8",
    )
    doc = load_html(path)
    assert doc.title == "Account security"
    assert doc.lang == "en"
    texts = [b.text for b in doc.blocks]
    assert "Reset your password." in texts
    assert "Reset" in texts
    assert not any("alert" in t for t in texts)


def test_load_documents_dedupes_identical_content(tmp_path):
    a = tmp_path / "a"
    b = tmp_path / "b"
    a.mkdir()
    b.mkdir()
    (a / "doc.md").write_text("# Same\n\nIdentical body.\n", encoding="utf-8")
    (b / "doc.md").write_text("# Same\n\nIdentical body.\n", encoding="utf-8")
    docs, warnings = load_documents([tmp_path], ["**/*.md"], [])
    assert len(docs) == 1
    assert any("duplicate content" in w for w in warnings)


def test_load_documents_disambiguates_duplicate_ids(tmp_path):
    (tmp_path / "a").mkdir()
    (tmp_path / "b").mkdir()
    (tmp_path / "a" / "doc.md").write_text("# A\n\nBody A.\n", encoding="utf-8")
    (tmp_path / "b" / "doc.md").write_text("# B\n\nBody B.\n", encoding="utf-8")
    docs, _ = load_documents([tmp_path], ["**/*.md"], [])
    ids = sorted(d.doc_id for d in docs)
    assert ids == ["doc", "doc-2"]
    assert sorted(d.title for d in docs) == ["A", "B"]


def test_empty_document_produces_warning():
    doc = LoadedDoc(doc_id="empty", title="Empty", source="empty.md", lang="en")
    chunks, warnings = chunk_documents([doc], ChunkConfig())
    assert chunks == []
    assert warnings and "no extractable text" in warnings[0]


def test_sample_kb_loads(repo_root):
    docs, warnings = load_documents(
        [repo_root / "examples" / "kb"],
        ["**/*.md", "**/*.html", "**/*.txt", "**/*.pdf", "**/*.docx"],
        [],
    )
    assert warnings == []
    assert len(docs) == 5
    langs = sorted({d.lang for d in docs})
    assert langs == ["en", "ru"]
    ids = {d.doc_id for d in docs}
    assert {"vpn-troubleshooting", "vpn-nastroyka", "billing-and-refunds", "oplata-i-vozvrat"} <= ids


def test_slugify_is_ascii_and_stable():
    assert slugify("VPN Troubleshooting!") == "vpn-troubleshooting"
    assert slugify("Оплата и возврат") == "doc"
    assert slugify("") == "doc"


def test_docx_loader_reads_headings_and_tables(tmp_path):
    body = """<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>VPN setup</w:t></w:r></w:p>
    <w:p><w:r><w:t>Use IKEv2 on Windows.</w:t></w:r></w:p>
    <w:tbl>
      <w:tr><w:tc><w:p><w:r><w:t>Error</w:t></w:r></w:p></w:tc>
             <w:tc><w:p><w:r><w:t>Fix</w:t></w:r></w:p></w:tc></w:tr>
    </w:tbl>
  </w:body>
</w:document>
"""
    path = tmp_path / "guide.docx"
    with zipfile.ZipFile(path, "w") as zf:
        zf.writestr("word/document.xml", body)
    doc = load_docx(path)
    assert doc.title == "VPN setup"
    assert doc.blocks[0].level == 1
    texts = [b.text for b in doc.blocks]
    assert "Use IKEv2 on Windows." in texts
    assert "Error | Fix" in texts
