// 应用账号只访问自己的库：Discovery 与 Tracking 共用一个 MongoDB 集群，
// 但逻辑上隔离 cityflow_discovery / cityflow_tracking，跨服务读取仍然走 RPC。
// 除 readWrite 外还需要 dbAdmin：服务启动时用 collMod 同步集合校验器，
// 商家投影重建用 renameCollection 原子切换集合，这两条命令都不在 readWrite 里。
// 这个脚本只在数据目录为空时由官方镜像的 entrypoint 执行一次。
function ensureAppUser(database, username, password) {
  if (!password) {
    throw new Error('missing password for ' + username);
  }
  const target = db.getSiblingDB(database);
  const roles = [
    { role: 'readWrite', db: database },
    { role: 'dbAdmin', db: database },
  ];
  try {
    target.createUser({
      user: username,
      pwd: password,
      roles: roles,
    });
  } catch (error) {
    // 重复初始化时 createUser 会报用户已存在，此时补齐角色即可。
    if (/already exists/i.test(String(error))) {
      target.grantRolesToUser(username, roles);
      return;
    }
    throw error;
  }
}

ensureAppUser('cityflow_discovery', 'discovery_app', process.env.MONGO_DISCOVERY_PASSWORD);
ensureAppUser('cityflow_tracking', 'tracking_app', process.env.MONGO_TRACKING_PASSWORD);