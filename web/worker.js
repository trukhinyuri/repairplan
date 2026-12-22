// Runs the Go program away from the page, so the sliders never freeze.
importScripts('wasm_exec.js');

const ready = new Promise((resolve) => { self.started = resolve; });

(async () => {
  const go = new Go();
  // Packed by the build, because not every server compresses .wasm files.
  const packed = await fetch('repairplan.wasm.gz');
  if (!packed.ok) throw new Error(`repairplan.wasm.gz: ${packed.status}`);
  const program = new Response(packed.body.pipeThrough(new DecompressionStream('gzip')), {
    headers: { 'Content-Type': 'application/wasm' },
  });
  const { instance } = await WebAssembly.instantiateStreaming(program, go.importObject);
  go.run(instance);
})().catch((e) => postMessage({ error: String(e) }));

self.onmessage = async ({ data: { id, call, args } }) => {
  await ready;
  postMessage({ id, answer: JSON.parse(self[call](...args)) });
};
