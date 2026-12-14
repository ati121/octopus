const CLIENT_ICONS: Record<string, { file: string; label: string; monochrome?: boolean }> = {
    claude: { file: 'claudecode-color.svg', label: 'Claude Code' },
    'claude-desktop': { file: 'claude-color.svg', label: 'Claude Desktop' },
    codex: { file: 'codex-color.svg', label: 'Codex' },
    'gemini-cli': { file: 'geminicli-color.svg', label: 'Gemini CLI' },
    agy: { file: 'antigravity-color.svg', label: 'Antigravity' },
    antigravity: { file: 'antigravity-color.svg', label: 'Antigravity' },
    dim: { file: 'dim-color.svg', label: 'Dim' },
    dimcode: { file: 'dim-color.svg', label: 'DimCode' },
    opencode: { file: 'opencode.svg', label: 'OpenCode', monochrome: true },
    openchamber: { file: 'openchamber.svg', label: 'OpenChamber', monochrome: true },
    mimocode: { file: 'mimocode.svg', label: 'MiMo Code', monochrome: true },
    deveco: { file: 'deveco-color.svg', label: 'DevEco' },
    pi: { file: 'pi.svg', label: 'Pi', monochrome: true },
    stepcode: { file: 'stepfun.svg', label: 'StepCode', monochrome: true },
    mothx: { file: 'mothx.png', label: 'MothX' },
    penguin: { file: 'penguin-color.svg', label: 'Penguin' },
    aside: { file: 'aside.svg', label: 'Aside', monochrome: true },
    omo: { file: 'omo.svg', label: 'OMO', monochrome: true },
    'prime-agent': { file: 'prime-agent.svg', label: 'Prime Agent', monochrome: true },
    mu: { file: 'mu.svg', label: 'Mu', monochrome: true },
    feynman: { file: 'feynman.svg', label: 'Feynman', monochrome: true },
    goose: { file: 'goose.svg', label: 'Goose', monochrome: true },
    cursor: { file: 'cursor.svg', label: 'Cursor', monochrome: true },
    zed: { file: 'zed.svg', label: 'Zed', monochrome: true },
    vscode: { file: 'vscode.svg', label: 'VS Code', monochrome: true },
    'zoo-code': { file: 'zoo-code.png', label: 'Zoo Code' },
    copilot: { file: 'githubcopilot.svg', label: 'GitHub Copilot', monochrome: true },
    'copilot-app': { file: 'copilot-app.png', label: 'Copilot App' },
    air: { file: 'air.svg', label: 'Air', monochrome: true },
    crush: { file: 'crush.png', label: 'Crush' },
    dsh: { file: 'deepseek-color.svg', label: 'DeepSeek' },
    'ds-bot': { file: 'deepseek-color.svg', label: 'DeepSeek Bot' },
    reasonix: { file: 'reasonix-color.svg', label: 'Reasonix' },
    commandcode: { file: 'commandcode.svg', label: 'CommandCode', monochrome: true },
    fx: { file: 'fx.svg', label: 'FX', monochrome: true },
    omp: { file: 'omp.svg', label: 'OMP', monochrome: true },
    hermes: { file: 'hermes.svg', label: 'Hermes Agent', monochrome: true },
    morph: { file: 'mistermorph-color.svg', label: 'MisterMorph' },
    kimi: { file: 'kimi.svg', label: 'Kimi', monochrome: true },
    'kimi-code-desktop': { file: 'kimi-code-desktop.png', label: 'Kimi Code Desktop' },
    'qwen-code': { file: 'qwen-color.svg', label: 'Qwen Code' },
    muse: { file: 'meta-color.svg', label: 'Muse' },
    oi: { file: 'oi.svg', label: 'OI', monochrome: true },
    empryo: { file: 'empryo-color.svg', label: 'Empryo' },
    nanobot: { file: 'nanobot-color.svg', label: 'Nanobot' },
    miniq: { file: 'miniq-color.svg', label: 'MiniQ' },
    paimon: { file: 'paimon.svg', label: 'Paimon', monochrome: true },
    astrbot: { file: 'astrbot.svg', label: 'AstrBot', monochrome: true },
    qwenpaw: { file: 'qwenpaw.svg', label: 'QwenPaw', monochrome: true },
    openclaw: { file: 'openclaw.svg', label: 'OpenClaw', monochrome: true },
    jcode: { file: 'jcode.svg', label: 'JCode', monochrome: true },
    vibe: { file: 'mistral-color.svg', label: 'Mistral Vibe' },
    avibe: { file: 'avibe.png', label: 'AVibe' },
    bub: { file: 'bub.svg', label: 'Bub', monochrome: true },
    'minimax-code': { file: 'minimax-color.svg', label: 'MiniMax Code' },
    droid: { file: 'factory.svg', label: 'Factory Droid', monochrome: true },
    cline: { file: 'cline.svg', label: 'Cline', monochrome: true },
    qoder: { file: 'qoder.svg', label: 'Qoder', monochrome: true },
    grok: { file: 'xai.svg', label: 'Grok', monochrome: true },
    kigi: { file: 'kigi.svg', label: 'Kigi', monochrome: true },
    'grok-app': { file: 'grok.svg', label: 'Grok App', monochrome: true },
    zcode: { file: 'zcode.png', label: 'ZCode' },
    workbuddy: { file: 'workbuddy-color.svg', label: 'WorkBuddy' },
    codebuddy: { file: 'codebuddy-color.svg', label: 'CodeBuddy' },
    infinitary: { file: 'infinitary-color.svg', label: 'Infinitary' },
    paseo: { file: 'paseo.svg', label: 'Paseo', monochrome: true },
    openbot: { file: 'openbot.png', label: 'OpenBot' },
    'craft-agents': { file: 'craft-agents-color.svg', label: 'Craft Agents' },
    obsidian: { file: 'obsidian.svg', label: 'Obsidian', monochrome: true },
    'tuanjie-cowork': { file: 'tuanjie-cowork-color.svg', label: 'Tuanjie Cowork' },
    popagent: { file: 'popagent.png', label: 'PopAgent' },
    'pi-desktop': { file: 'pi-desktop.png', label: 'Pi Desktop' },
    liveagent: { file: 'liveagent-color.svg', label: 'LiveAgent' },
    raycast: { file: 'raycast.svg', label: 'Raycast', monochrome: true },
    tinycast: { file: 'tinycast.svg', label: 'TinyCast', monochrome: true },
    wox: { file: 'wox.svg', label: 'Wox', monochrome: true },
    juggler: { file: 'juggler.svg', label: 'Juggler', monochrome: true },
    'nextai-translator': { file: 'nextai-translator.svg', label: 'NextAI Translator', monochrome: true },
    t3code: { file: 't3code.svg', label: 'T3 Code', monochrome: true },
    orca: { file: 'orca.png', label: 'Orca' },
    openmausbot: { file: 'openmausbot-color.svg', label: 'OpenMausBot' },
    kun: { file: 'kun.png', label: 'Kun' },
    'nowledge-mem': { file: 'nowledge-mem.png', label: 'Nowledge Mem' },
    hanako: { file: 'hanako.png', label: 'Hanako' },
    atomcode: { file: 'atomcode.png', label: 'AtomCode' },
    'open-code-review': { file: 'open-code-review.svg', label: 'Open Code Review', monochrome: true },
    snow: { file: 'snow.png', label: 'Snow' },
    alma: { file: 'alma.png', label: 'Alma' },
    shelley: { file: 'shelley-color.svg', label: 'Shelley' },
    cindy: { file: 'cindy.png', label: 'Cindy' },
    aionui: { file: 'aionui.svg', label: 'AionUI', monochrome: true },
    cherrystudio: { file: 'cherrystudio-color.svg', label: 'Cherry Studio' },
    lody: { file: 'lody.png', label: 'Lody' },
    magpie: { file: 'magpie.svg', label: 'Magpie', monochrome: true },
    curl: { file: 'curl.svg', label: 'curl', monochrome: true },
    lobehub: { file: 'lobehub-color.svg', label: 'LobeHub' },
    flowdown: { file: 'flowdown-color.svg', label: 'FlowDown' },
    bob: { file: 'bob-color.svg', label: 'Bob' },
    kettu: { file: 'kettu-color.svg', label: 'Kettu' },
    amp: { file: 'amp-color.svg', label: 'Amp' },
    catpaw: { file: 'catpaw.png', label: 'CatPaw' },
    proval: { file: 'proval-color.svg', label: 'Proval' },
    memory: { file: 'memory.svg', label: 'Memory', monochrome: true },
    hindsight: { file: 'hindsight.png', label: 'Hindsight' },
    'cc-haha': { file: 'cc-haha.svg', label: 'CC-Haha', monochrome: true },
    'roo-code': { file: 'roocode.svg', label: 'Roo Code', monochrome: true },
    kilo: { file: 'kilo.svg', label: 'Kilo Code', monochrome: true },
    kiro: { file: 'kiro-color.svg', label: 'Kiro' },
    trae: { file: 'trae.svg', label: 'Trae', monochrome: true },
    windsurf: { file: 'windsurf.svg', label: 'Windsurf', monochrome: true },
    openviking: { file: 'openviking.png', label: 'OpenViking' },
    devin: { file: 'devin.svg', label: 'Devin', monochrome: true },
};

export function getClientAgentLabel(client: string | undefined): string {
    if (!client || !Object.hasOwn(CLIENT_ICONS, client)) return '';
    return CLIENT_ICONS[client].label;
}

export function ClientAgentIcon({ client }: { client: string | undefined }) {
    const icon = client && Object.hasOwn(CLIENT_ICONS, client) ? CLIENT_ICONS[client] : undefined;

    if (!icon) {
        return (
            <svg className="size-4 shrink-0 text-muted-foreground" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                <path d="M8 2.2 13.2 5.1v5.8L8 13.8 2.8 10.9V5.1Z M8 8v5.8 M2.8 5.1 8 8l5.2-2.9" stroke="currentColor" strokeWidth="1.4" strokeLinejoin="round" />
            </svg>
        );
    }

    const iconUrl = `url("/client-icons/${icon.file}")`;

    return (
        <span
            className="inline-block size-4 shrink-0"
            style={icon.monochrome ? {
                backgroundColor: 'currentColor',
                maskImage: iconUrl,
                maskPosition: 'center',
                maskRepeat: 'no-repeat',
                maskSize: 'contain',
            } : {
                backgroundImage: iconUrl,
                backgroundPosition: 'center',
                backgroundRepeat: 'no-repeat',
                backgroundSize: 'contain',
            }}
            aria-hidden="true"
        />
    );
}
