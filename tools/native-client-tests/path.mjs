import {createRequire} from 'node:module';
import {dirname,join} from 'node:path';
import {accessSync,constants} from 'node:fs';
import {fileURLToPath} from 'node:url';
const [provider,set='minimum']=process.argv.slice(2);
const sets={minimum:process.platform==='darwin'?'./macos/':'./',current:'./current/'};
if(!sets[set]) throw Error('Expected minimum or current');
const root=fileURLToPath(new URL(sets[set],import.meta.url));
if(provider==='directory') {
  process.stdout.write(root+'\n');
  process.exit();
}
const require=createRequire(join(root,'package.json'));
const pins=require('./package.json').dependencies;
const pinned=(name,pin)=>{
  const manifest=require(`${name}/package.json`);
  if(manifest.version!==pins[pin]) throw Error(`${name} fixture version mismatch`);
  return {manifest,directory:dirname(require.resolve(`${name}/package.json`))};
};
let path;
if(provider==='codex') {
  path=join(pinned('@openai/codex','@openai/codex').directory,'bin/codex.js');
} else if(provider==='claude') {
  if(!['linux','darwin'].includes(process.platform)) throw Error('Native sandbox fixtures require macOS/Linux');
  const suffix=process.platform==='linux'&&!process.report.getReport().header.glibcVersionRuntime?'-musl':'';
  // npm --ignore-scripts intentionally leaves the wrapper placeholder intact.
  // Execute the integrity-checked optional native package directly.
  path=join(pinned(`@anthropic-ai/claude-code-${process.platform}-${process.arch}${suffix}`,'@anthropic-ai/claude-code').directory,'claude');
} else if(provider==='gemini') {
  const {manifest,directory}=pinned('@google/gemini-cli','@google/gemini-cli');
  path=join(directory,manifest.bin.gemini);
} else throw Error('Expected codex, claude, gemini or directory');
accessSync(path,constants.X_OK);
process.stdout.write(path+'\n');
