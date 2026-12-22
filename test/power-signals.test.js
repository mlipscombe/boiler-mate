const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {test} = require('node:test');
const vm = require('node:vm');

test('saved power signals and history requests use operating output, including idle zeros', async () => {
  const old = ['advanced_data.boiler_power_actual', 'operating_data.power_pct',
    'advanced_data.boiler_power_kw', 'operating_data.boiler_temp'];
  const expected = ['operating_data.power_pct', 'operating_data.power_kw', 'operating_data.boiler_temp'];
  const context = vm.createContext({
    URLSearchParams,
    localStorage: {getItem: key => ['boilermate.signals', 'boilermate.metrics'].includes(key) ? JSON.stringify(old) : null},
    window: {addEventListener() {}},
    document: {addEventListener() {}, querySelector: () => ({addEventListener() {}})},
    // Keep startup pending so no browser or live controller is needed.
    fetch: () => new Promise(() => {}),
  });
  vm.runInContext(readFileSync(require.resolve('../internal/webui/assets/app.js'), 'utf8'), context);
  const run = code => vm.runInContext(code, context);
  assert.deepEqual([...run('chosenSignals')], expected);
  assert.deepEqual([...run('chosenMetrics')], expected);
  run('status.data = {operating_data:{values:{power_pct:0,power_kw:0,boiler_temp:55}}, advanced_data:{values:{boiler_power_actual:90,boiler_power_kw:36}}}');
  assert.deepEqual([...run('measurementKeys([])')].sort(), expected.slice().sort());
  assert.equal(run("liveReadingKeys().includes('advanced_data.boiler_power_actual')"), true);
  assert.equal(run("signal('advanced_data.boiler_power_actual')"), 90);
  assert.equal(run('signal(chosenSignals[0])'), 0);
  assert.equal(run('signal(chosenSignals[1])'), 0);
  context.fetch = async url => {
    assert.deepEqual(new URL(url, 'http://localhost').searchParams.getAll('series'), expected);
    return {ok:true, json: () => ({})};
  };
  await run('loadHistory(chosenSignals, 3600)');
});
