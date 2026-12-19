// A single SystemJS module, using Grafana's own UI and runtime. No CDN,
// separately bundled React, or token in browser query state.
System.register(['react', '@grafana/data', '@grafana/runtime', '@grafana/ui', 'rxjs'], (expose) => {
  let React, data, runtime, ui, rx;
  return {
    setters: [
      m => { React = m; }, m => { data = m; }, m => { runtime = m; },
      m => { ui = m; }, m => { rx = m; },
    ],
    execute() {
      const h = React.createElement;
      const defaultSQL = 'SELECT timestamp, message, level, service, trace_id, log_id FROM logs ORDER BY timestamp DESC LIMIT 50';

      function toFrame(refId, result) {
        const { columns, rows } = result;
        const isLogs = columns.includes('timestamp') && (columns.includes('message') || columns.includes('msg_preview'));
        const fields = columns.map((name, i) => {
          const values = rows.map(row => row[i]);
          const value = values.find(v => v != null);
          if (name === 'timestamp') {
            return { name: 'Time', type: data.FieldType.time, values: values.map(v => v && Date.parse(v)) };
          }
          const type = typeof value === 'number' ? data.FieldType.number :
            typeof value === 'boolean' ? data.FieldType.boolean : data.FieldType.string;
          return { name, type, values };
        });
        if (isLogs) {
          const rank = name => name === 'Time' ? 0 : name === 'message' ? 1 : name === 'msg_preview' ? 2 : 3;
          fields.sort((a, b) => rank(a.name) - rank(b.name));
        }
        return data.createDataFrame({
          name: 'Cairn', refId, fields,
          meta: {
            preferredVisualisationType: isLogs ? 'logs' : 'table',
            custom: { scannedBytes: result.scanned_bytes, files: result.file_count },
            notices: (result.hints || []).map(text => ({ severity: 'info', text })),
          },
        });
      }

      class Cairn extends data.DataSourceApi {
        constructor(settings) {
          super(settings);
          this.base = settings.url;
        }

        getDefaultQuery() { return { sql: defaultSQL }; }

        async submit(sql, from, to, dry = false) {
          const request = {
            url: this.base + '/query',
            method: 'POST',
            data: { sql, time_range: { from, to }, dry_run: dry },
            showErrorAlert: false,
          };
          try {
            const response = await rx.lastValueFrom(runtime.getBackendSrv().fetch(request));
            return response.data;
          } catch (error) {
            const issue = error.data || {};
            throw new Error([issue.code, issue.message, issue.hint].filter(Boolean).join(' · ') ||
              'Cairn query failed. Check the server address and read key.');
          }
        }

        async query(request) {
          const frames = [];
          // Run one statement at a time so a panel with several targets
          // does not consume both query slots on a small Cairn instance.
          for (const target of request.targets) {
            if (target.hide) continue;
            const result = await this.submit(
              target.sql?.trim() || defaultSQL, request.range.from.toISOString(), request.range.to.toISOString()
            );
            frames.push(toFrame(target.refId, result));
          }
          return { data: frames };
        }

        async testDatasource() {
          try {
            const now = Date.now();
            const check = await this.submit('SELECT count(*) FROM logs',
              new Date(now - 60000).toISOString(), new Date(now).toISOString(), true);
            if (typeof check.scanned_bytes !== 'number') throw new Error('Unexpected response from Cairn.');
            return { status: 'success', message: 'Cairn accepted the read key.' };
          } catch (e) {
            return { status: 'error', message: e.message };
          }
        }
      }

      function ConfigEditor({ options, onOptionsChange }) {
        const configured = !!options.secureJsonFields?.token;
        const endpoint = options.jsonData.endpoint || '';
        const saveSecret = token => onOptionsChange({
          ...options,
          secureJsonFields: { ...options.secureJsonFields, token: false },
          secureJsonData: { ...options.secureJsonData, token },
        });
        return h('div', null,
          h(ui.Field, { label: 'Cairn server', description: 'Use the HTTPS origin reachable from the Grafana server.' },
            h(ui.Input, {
              'aria-label': 'Cairn server', placeholder: 'https://logs.example.com', value: endpoint,
              onChange: e => {
                const next = e.currentTarget.value.trim();
                onOptionsChange({ ...options, access: 'proxy', url: next, jsonData: { ...options.jsonData, endpoint: next } });
              },
              onBlur: e => {
                const origin = e.currentTarget.value.trim().replace(/\/+$/, '');
                onOptionsChange({ ...options, access: 'proxy', url: origin, jsonData: { ...options.jsonData, endpoint: origin } });
              },
            })),
          h(ui.Field, { label: 'Read key', description: 'Create a dedicated AI read key scoped to the services and time range for this data source.' },
            configured ?
              h(ui.Button, { variant: 'secondary', type: 'button', onClick: () => saveSecret('') }, 'Replace saved key') :
              h(ui.Input, { type: 'password', autoComplete: 'new-password', 'aria-label': 'Cairn read key',
                value: options.secureJsonData?.token || '', onChange: e => saveSecret(e.currentTarget.value) })));
      }

      function QueryEditor({ query, onChange, onRunQuery }) {
        const run = e => {
          if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
            e.preventDefault();
            onRunQuery();
          }
        };
        return h('div', null,
          h(ui.Field, { label: 'Cairn SQL', description: 'One SELECT from logs. Uses the Grafana time range. Press Ctrl/⌘ Enter to run.' },
            h(ui.TextArea, {
              'aria-label': 'Cairn SQL', rows: 3, value: query.sql ?? defaultSQL, spellCheck: false,
              onChange: e => onChange({ ...query, sql: e.currentTarget.value }), onKeyDown: run,
            })),
          h(ui.Button, { type: 'button', variant: 'secondary', size: 'sm', onClick: onRunQuery }, 'Run Cairn query'));
      }

      expose('plugin', new data.DataSourcePlugin(Cairn).setConfigEditor(ConfigEditor).setQueryEditor(QueryEditor));
    },
  };
});
