#!/usr/bin/env python3
"""Refresh the guide's offline source reader from an explicit list of source files.

This helper changes only the generated source-reader block in pulse-guide.html.
It never starts Pulse, reads local credentials, or contacts another service.
For a Java reader, think of it as a tiny documentation resource-generation task.
"""
import argparse
import hashlib
from html import escape
from pathlib import Path
import re

ROOT = Path(__file__).resolve().parents[1]
GUIDE = ROOT / 'docs' / 'pulse-guide.html'
START = '<!-- BEGIN OFFLINE SOURCE READER -->'
END = '<!-- END OFFLINE SOURCE READER -->'
# This allowlist contains repository source files only.
# IDs stay stable when source line numbers change, like named JavaDoc anchors.
SOURCES = {
    'make': 'Makefile',
    'dev': 'scripts/dev',
    'database': 'scripts/database.py',
    'pulse': 'cmd/pulse/main.go',
    'demo': 'cmd/demo/main.go',
    'server': 'internal/server/server.go',
    'demo-controls': 'internal/server/demo.go',
    'auth': 'internal/auth/auth.go',
    'rate-limit': 'internal/server/rate_limit.go',
    'store': 'internal/store/store.go',
    'worker': 'internal/worker/worker.go',
    'checker': 'internal/checker/checker.go',
    'events': 'internal/events/events.go',
    'metrics': 'internal/metrics/metrics.go',
    'schema': 'migrations/001_initial.sql',
    'retention': 'migrations/002_checks_retention.sql',
    'migrations': 'migrations/migrations.go',
    'web-embed': 'web/embed.go',
    'browser': 'web/app.js',
    'page': 'web/index.html',
    'style': 'web/style.css',
    'module': 'go.mod',
    'integration': 'internal/server/integration_test.go',
    'monitor-test': 'internal/store/monitor_update_integration_test.go',
    'checker-test': 'internal/checker/checker_test.go',
    'testdb': 'internal/testdb/testdb.go',
    'browser-test': 'web/app.test.cjs',
    'database-test': 'scripts/database_test.py',
    'guide-tool': 'scripts/refresh_guide.py',
}
# A few callbacks have no function name. Give their actual registration/action
# lines readable anchors so a workflow can point to the precise entry point.
CALLBACKS = {
    'demo': {'health': 'mux.HandleFunc("GET /health"',
             'fail': 'mux.HandleFunc("POST /fail"',
             'recover': 'mux.HandleFunc("POST /recover"'},
    'browser': {'submit': 'root.addEventListener("submit"',
                'click': 'root.addEventListener("click"',
                'demo-action': 'if (action === "demo")',
                'publish-action': 'if (action === "publish")',
                'flags-action': 'if (["pause", "visibility"].includes(action))',
                'delete-action': 'if (action === "delete")'},
}


def anchors_for(source_id, path, lines):
    """Find declarations and named callback lines without changing the source.

    @param source_id Stable file identifier used by the HTML links.
    @param path Original file path, used to choose the simple declaration pattern.
    @param lines Source lines without newline characters.
    @return A mapping of one-based line numbers to stable anchor names.

    This is an index, not a compiler or syntax highlighter. Exact source text is
    copied separately; missing or duplicate names fail instead of guessing.
    """
    patterns = {
        '.go': r'^func (?:\([^)]*\) )?(\w+)\(',
        '.py': r'^def (\w+)\(',
        '.js': r'^(?:async )?function (\w+)\(',
        '.sql': r'^CREATE (?:TABLE|(?:UNIQUE )?INDEX) (\w+)',
    }
    pattern = r'^([a-z][a-z-]*):' if path.name == 'Makefile' else patterns.get(path.suffix)
    result, used = {}, set()

    def add(number, name):
        """Register one unique anchor, analogous to adding a named bookmark."""
        anchor = f'code-{source_id}-{name}'
        if anchor in used:
            raise ValueError(f'Duplicate source anchor: {anchor}')
        used.add(anchor)
        result.setdefault(number, []).append(anchor)

    if pattern:
        for number, line in enumerate(lines, 1):
            match = re.match(pattern, line)
            if match:
                add(number, match.group(1))
    for name, needle in CALLBACKS.get(source_id, {}).items():
        matches = [n for n, line in enumerate(lines, 1) if needle in line]
        if len(matches) != 1:
            raise ValueError(f'Expected one source location for {source_id}/{name}')
        add(matches[0], name)
    return result


def source_reader():
    """Build escaped, line-numbered HTML for the allowlisted source files.

    @return HTML containing full source snapshots, original-file links, and hashes.

    Escaping is essential: a JavaScript string containing HTML must appear as
    text, never become a new element or executable script inside the guide.
    """
    chunks = ['<div class="source-library" id="source-library">']
    for source_id, relative in SOURCES.items():
        path = (ROOT / relative).resolve()
        if not path.is_relative_to(ROOT):
            raise ValueError(f'Source file is outside the repository: {relative}')
        text = path.read_text()
        lines = text.splitlines()
        anchors = anchors_for(source_id, path, lines)
        digest = hashlib.sha256(text.encode()).hexdigest()
        href = '../' + relative
        names = ' '.join(name for values in anchors.values() for name in values)
        chunks.append(f'<details class="source-file" id="code-{source_id}" data-source-path="{escape(relative, quote=True)}" data-sha256="{digest}" data-search="{escape(relative + " " + names, quote=True)}">')
        chunks.append(f'<summary><strong>{escape(relative)}</strong><span class="small"> · {len(lines)} lines</span></summary>')
        chunks.append(f'<div class="source-actions"><a href="{escape(href, quote=True)}" target="_blank" rel="noopener">Open original local file ↗</a><a class="source-return" href="#demo">← Back to the demo</a></div>')
        chunks.append('<p class="small">Full source snapshot. Open the original for the latest working copy; run the refresh command after editing source.</p>')
        chunks.append('<pre class="source-code" tabindex="0" aria-label="Source code with line numbers"><code>')
        for number, line in enumerate(lines, 1):
            for anchor in anchors.get(number, []):
                chunks.append(f'<span class="code-anchor" id="{anchor}"></span>')
            comment = ' source-comment' if line.lstrip().startswith(('//', '#', '--')) else ''
            chunks.append(f'<span class="code-line{comment}" id="code-{source_id}-L{number}"><a class="line-number" href="#code-{source_id}-L{number}" aria-label="Line {number}">{number}</a><span class="source-text">{escape(line)}</span></span>')
        chunks.append('</code></pre></details>')
    chunks.append('</div>')
    return '\n'.join(chunks)


def main():
    """Refresh the generated block, or verify it with the --check flag.

    @return None; exits with a clear message when a snapshot or link is stale.

    Narrative chapters stay untouched. No database or network code runs here.
    """
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--check', action='store_true', help='verify snapshots and code links without writing')
    args = parser.parse_args()
    document = GUIDE.read_text()
    if document.count(START) != 1 or document.count(END) != 1:
        raise SystemExit('Expected exactly one source-reader marker pair in the guide.')
    before, rest = document.split(START, 1)
    old_block, after = rest.split(END, 1)
    block = '\n' + source_reader() + '\n'
    updated = before + START + block + END + after
    ids = set(re.findall(r'\bid="([^"]+)"', updated))
    links = set(re.findall(r'href="#(code-[^"]+)"', updated))
    missing = sorted(links - ids)
    if missing:
        raise SystemExit('Missing source links: ' + ', '.join(missing))
    if args.check:
        if old_block != block:
            raise SystemExit('Source snapshots are stale. Run python3 scripts/refresh_guide.py')
        print(f'Guide source snapshots and links match {len(SOURCES)} local files.')
    else:
        GUIDE.write_text(updated)
        print(f'Refreshed {len(SOURCES)} source files inside docs/pulse-guide.html')


if __name__ == '__main__':
    main()
